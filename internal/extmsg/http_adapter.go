package extmsg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// csrfHeaderName mirrors internal/api/city_scope.go:csrfHeaderName.
// http_adapter's outbound requests must set it because adapters often
// register a callback URL pointing at gc's own /svc/<service>/publish
// proxy (proxy_process mode), which is gated by the same CSRF check
// gc's CLI client already passes. Defined locally to avoid an import
// cycle on internal/api.
const csrfHeaderName = "X-GC-Request"

const publishTimeout = 30 * time.Second

var errInvalidCallback = errors.New("invalid publish callback")

// HTTPAdapter implements TransportAdapter by forwarding publish requests
// to an external HTTP service at callbackURL. Used for out-of-process
// adapters that register via the API.
type HTTPAdapter struct {
	name              string
	callbackURL       string
	capabilities      AdapterCapabilities
	replyInstructions string
	envelopeFormat    string
	client            *http.Client
	localProxy        bool
}

// NewHTTPAdapter creates an HTTPAdapter that forwards to callbackURL.
func NewHTTPAdapter(name, callbackURL string, caps AdapterCapabilities) *HTTPAdapter {
	return &HTTPAdapter{
		name:         name,
		callbackURL:  callbackURL,
		capabilities: caps,
		client: &http.Client{
			Timeout: publishTimeout,
		},
	}
}

// WithLocalTransport routes this adapter's callbacks through rt when the
// callback URL names cityName's own workspace-service path
// (http://<loopback host>[:port]/v0/city/{cityName}/svc/{name}[/...]): the
// registration shape every proxy_process adapter uses. rt is the API's
// in-process transport for that city's /svc proxy, so those callbacks reach
// the adapter without dialing any TCP listener, and no redirect is followed.
// Any other callback, or a nil rt, keeps the network client.
func (a *HTTPAdapter) WithLocalTransport(cityName string, rt http.RoundTripper) *HTTPAdapter {
	if rt != nil && namesOwnServicePath(a.callbackURL, cityName) {
		a.localProxy = true
		a.client = &http.Client{Timeout: a.client.Timeout, Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	return a
}

// namesOwnServicePath reports whether callbackURL is a plain-http URL on a
// loopback host whose path is /v0/city/{cityName}/svc/{name}, optionally
// followed by more path, written plainly: no empty, "." or ".." segment, no
// escaped spelling, no query and no fragment.
func namesOwnServicePath(callbackURL, cityName string) bool {
	u, err := url.Parse(callbackURL)
	if err != nil || u.Scheme != "http" || u.User != nil || cityName == "" ||
		u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	segments := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return len(segments) >= 5 &&
		segments[0] == "v0" && segments[1] == "city" && segments[2] == cityName && segments[3] == "svc"
}

// WithReplyInstructions sets the adapter-supplied reply-instruction
// template (see ReplyInstructionsProvider) and returns the adapter for
// chaining at construction. Empty keeps the generic reminder fallback.
func (a *HTTPAdapter) WithReplyInstructions(template string) *HTTPAdapter {
	a.replyInstructions = template
	return a
}

// WithEnvelopeFormat sets the reminder format validated by adapter registration.
// Empty and "long" preserve the default; "short" uses compact envelope labels.
func (a *HTTPAdapter) WithEnvelopeFormat(format string) *HTTPAdapter {
	a.envelopeFormat = format
	return a
}

// EnvelopeFormat returns the registered reminder format, defaulting to "long".
func (a *HTTPAdapter) EnvelopeFormat() string {
	if a.envelopeFormat == "" {
		return "long"
	}
	return a.envelopeFormat
}

// Name returns the adapter name.
func (a *HTTPAdapter) Name() string { return a.name }

// Capabilities returns the adapter capabilities.
func (a *HTTPAdapter) Capabilities() AdapterCapabilities { return a.capabilities }

// ReplyInstructions implements ReplyInstructionsProvider.
func (a *HTTPAdapter) ReplyInstructions() string { return a.replyInstructions }

// VerifyAndNormalizeInbound is not used for HTTP adapters — out-of-process
// adapters verify and normalize on their side before posting to the API.
func (a *HTTPAdapter) VerifyAndNormalizeInbound(_ context.Context, _ InboundPayload) (*ExternalInboundMessage, error) {
	return nil, fmt.Errorf("HTTP adapter %q does not support raw inbound verification: %w", a.name, ErrAdapterUnsupported)
}

// Publish forwards a publish request to the adapter's callback URL.
func (a *HTTPAdapter) Publish(ctx context.Context, req PublishRequest) (*PublishReceipt, error) {
	if refusal := a.publishRefusal(req); refusal != nil {
		return refusal, nil
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling publish request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.callbackURL+"/publish", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: creating HTTP request: %w", errInvalidCallback, err)
	}
	if u := httpReq.URL; (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return refusedPublish(req, PublishFailureTransient), nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// See csrfHeaderName above for why this is required on outbound
	// callbacks. Harmless when callbackURL is an external HTTP listener.
	httpReq.Header.Set(csrfHeaderName, "true")

	resp, err := a.client.Do(httpReq)
	if err != nil {
		// A response timeout or a dropped connection can follow a successful
		// post. Only a dial failure establishes that dispatch never happened.
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" {
			return unknownPublish(req.Conversation, req.IdempotencyKey), nil
		}
		return refusedPublish(req, PublishFailureTransient), nil
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
		// The workspace proxy marks local readiness and dial failures,
		// stripping this header from responses it forwards from upstream.
		if a.localProxy && resp.Header.Get("X-GC-Proxy-Not-Forwarded") == "true" {
			return refusedPublish(req, PublishFailureTransient), nil
		}
		return unknownPublish(req.Conversation, req.IdempotencyKey), nil
	}
	if resp.StatusCode >= 400 {
		kind := PublishFailureTransient
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			kind = PublishFailureAuth
		case resp.StatusCode == http.StatusNotFound:
			kind = PublishFailureNotFound
		case resp.StatusCode == http.StatusTooManyRequests:
			kind = PublishFailureRateLimited
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			kind = PublishFailurePermanent
		}
		return refusedPublish(req, kind), nil
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var wire wirePublishReceipt
	if err != nil || json.Unmarshal(respBody, &wire) != nil {
		return unknownPublish(req.Conversation, req.IdempotencyKey), nil
	}
	// A provider-side transport timeout can arrive as an adapter's
	// transient failure. It does not establish that the post was refused.
	receipt := wire.toPublishReceipt()
	if receipt.Delivered == nil || (!receipt.Accepted() && (receipt.FailureKind == PublishFailureTransient || receipt.FailureKind == PublishFailureUnknown)) {
		receipt.Delivered = nil
		receipt.FailureKind = PublishFailureUnknown
		receipt.IdempotencyKey = req.IdempotencyKey
		if receipt.Conversation == (ConversationRef{}) {
			receipt.Conversation = req.Conversation
		}
	}
	return receipt, nil
}

func (a *HTTPAdapter) publishRefusal(req PublishRequest) *PublishReceipt {
	if a.callbackURL == "" {
		return refusedPublish(req, PublishFailureUnsupported)
	}
	return nil
}

func refusedPublish(req PublishRequest, kind PublishFailureKind) *PublishReceipt {
	return &PublishReceipt{Conversation: req.Conversation, Delivered: new(false), FailureKind: kind, IdempotencyKey: req.IdempotencyKey}
}

// wirePublishReceipt mirrors PublishReceipt with the snake_case json tags
// adapters write on the /publish response body. PublishReceipt itself is
// intentionally untagged — it is exposed via the Huma API as
// OutboundResult.Receipt where PascalCase is the public contract — so we
// use this intermediate type at the wire boundary instead of changing
// PublishReceipt's serialization shape.
//
// Without this shim, json.Unmarshal into the untagged PublishReceipt
// silently zeroes MessageID, FailureKind, RetryAfter, and Metadata,
// because Go's case-insensitive field match does not bridge the
// underscore boundary (e.g. "message_id" does not match "MessageID").
type wirePublishReceipt struct {
	MessageID    string             `json:"message_id,omitempty"`
	Conversation ConversationRef    `json:"conversation"`
	Delivered    *bool              `json:"delivered"`
	FailureKind  PublishFailureKind `json:"failure_kind,omitempty"`
	RetryAfter   time.Duration      `json:"retry_after,omitempty"`
	Metadata     map[string]string  `json:"metadata,omitempty"`
}

func (w wirePublishReceipt) toPublishReceipt() *PublishReceipt {
	return &PublishReceipt{
		MessageID:    w.MessageID,
		Conversation: w.Conversation,
		Delivered:    w.Delivered,
		FailureKind:  w.FailureKind,
		RetryAfter:   w.RetryAfter,
		Metadata:     w.Metadata,
	}
}

// EnsureChildConversation forwards a child conversation request to the
// adapter's callback URL.
func (a *HTTPAdapter) EnsureChildConversation(ctx context.Context, ref ConversationRef, label string) (*ConversationRef, error) {
	if a.callbackURL == "" {
		return nil, ErrAdapterUnsupported
	}

	body, err := json.Marshal(map[string]any{
		"conversation": ref,
		"label":        label,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.callbackURL+"/child-conversation", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(csrfHeaderName, "true")

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("adapter returned status %d", resp.StatusCode)
	}

	var childRef ConversationRef
	if err := json.NewDecoder(resp.Body).Decode(&childRef); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return &childRef, nil
}
