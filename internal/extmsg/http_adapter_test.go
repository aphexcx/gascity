package extmsg

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type publishTimeoutTransport struct{}

func (publishTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_, err := io.Copy(io.Discard, r.Body)
	closeErr := r.Body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return nil, context.DeadlineExceeded
}

func TestHTTPAdapterChildCallbackPrivacy(t *testing.T) {
	for _, host := range []string{"private.invalid:bad", "private.invalid"} {
		t.Run(host, func(t *testing.T) {
			adapter := NewHTTPAdapter("test", "https://"+host+"/path?dummy-query", AdapterCapabilities{})
			adapter.client.Transport = publishTimeoutTransport{}
			_, err := adapter.EnsureChildConversation(t.Context(), ConversationRef{}, "test")
			if err == nil || strings.Contains(err.Error(), "private.invalid") || strings.Contains(err.Error(), "dummy-query") {
				t.Fatal("expected sanitized child callback error")
			}
		})
	}
}

func TestHTTPAdapterPublishUncertainDelivery(t *testing.T) {
	adapter := NewHTTPAdapter("test", "http://local.invalid", AdapterCapabilities{})
	adapter.client.Transport = publishTimeoutTransport{}
	receipt, err := adapter.Publish(t.Context(), PublishRequest{IdempotencyKey: "attempt"})
	if err != nil || receipt.FailureKind != "unknown" {
		t.Fatalf("deadline after dispatch: receipt=%+v, err=%v", receipt, err)
	}
}

func TestHTTPAdapterUnknownPreservesReceipt(t *testing.T) {
	adapter := NewHTTPAdapter("test", "http://local.invalid", AdapterCapabilities{})
	adapter.client.Transport = &recordingTransport{reply: `{
		"delivered":false,"failure_kind":"transient","retry_after":3000000000,
		"message_id":"m1","conversation":{"conversation_id":"thread"},
		"metadata":{"error":"provider timed out"}
	}`}
	ref := testConversationRef()
	ref.ParentConversationID = "parent"
	ref.Kind = ConversationThread
	r, err := adapter.Publish(t.Context(), PublishRequest{Conversation: ref, IdempotencyKey: "attempt"})
	if err != nil {
		t.Fatal(err)
	}
	ref.ConversationID = "thread"
	if r.Delivered != nil || r.FailureKind != PublishFailureUnknown || r.IdempotencyKey != "attempt" ||
		r.RetryAfter != 3*time.Second || r.MessageID != "m1" || r.Conversation != ref ||
		r.Metadata["error"] != "provider timed out" {
		t.Fatalf("lost transient receipt fields: %+v", r)
	}
}

// TestHTTPAdapterPublishSetsCSRFHeader pins that HTTPAdapter.Publish sets
// X-GC-Request on the outbound request. When an adapter registers a
// callback URL pointing at gc's own /svc/<service>/publish proxy
// (proxy_process mode — the standard slack-pack registration shape), gc's
// CSRF gate at internal/api/handler_services.go:serviceRequestAllowed
// requires the header on private-service-proxy mutations and 403s the
// request without it. Without the header, every Publish call silently
// returns FailureKind=auth and the message never reaches the actual
// adapter. See gastownhall/gascity#1817.
func TestHTTPAdapterPublishSetsCSRFHeader(t *testing.T) {
	t.Parallel()

	// Pass observations from the handler goroutine to the test
	// goroutine via a buffered channel — receiving on the channel
	// happens-before the test's assertions, satisfying the Go memory
	// model. A bare shared variable would race.
	gotHeader := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if !strings.HasSuffix(r.URL.Path, "/publish") {
			t.Errorf("expected /publish suffix, got %s", r.URL.Path)
		}
		gotHeader <- r.Header.Get(csrfHeaderName)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wirePublishReceipt{
			MessageID: "ts-100",
			Conversation: ConversationRef{
				Provider:       "slack",
				ConversationID: "C123",
				Kind:           ConversationRoom,
			},
			Delivered: new(true),
		})
	}))
	defer server.Close()

	adapter := NewHTTPAdapter("test", server.URL, AdapterCapabilities{})
	receipt, err := adapter.Publish(context.Background(), PublishRequest{
		Conversation: ConversationRef{
			Provider:       "slack",
			ConversationID: "C123",
			Kind:           ConversationRoom,
		},
		Text: "hello",
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !receipt.Accepted() {
		t.Fatalf("expected Delivered=true, got receipt=%+v", receipt)
	}
	select {
	case h := <-gotHeader:
		if h != "true" {
			t.Fatalf("expected %s=%q on outbound request, got %q. "+
				"This header is required by gc's /svc-proxy CSRF gate when the "+
				"adapter callback URL points at a gc-internal proxy.",
				csrfHeaderName, "true", h)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server handler was never invoked; request did not reach the callback URL")
	}
}

// TestHTTPAdapterEnsureChildConversationSetsCSRFHeader pins the same
// header on the sibling /child-conversation callback. Same /svc-proxy
// CSRF reasoning applies — without the header, child-conversation
// requests against a /svc-proxy callback URL also 403 silently.
func TestHTTPAdapterEnsureChildConversationSetsCSRFHeader(t *testing.T) {
	t.Parallel()

	gotHeader := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if !strings.HasSuffix(r.URL.Path, "/child-conversation") {
			t.Errorf("expected /child-conversation suffix, got %s", r.URL.Path)
		}
		gotHeader <- r.Header.Get(csrfHeaderName)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ConversationRef{
			Provider:             "slack",
			ConversationID:       "C123-thread",
			Kind:                 ConversationThread,
			ParentConversationID: "C123",
		})
	}))
	defer server.Close()

	adapter := NewHTTPAdapter("test", server.URL, AdapterCapabilities{})
	parent := ConversationRef{
		Provider:       "slack",
		ConversationID: "C123",
		Kind:           ConversationRoom,
	}
	if _, err := adapter.EnsureChildConversation(context.Background(), parent, "test-label"); err != nil {
		t.Fatalf("EnsureChildConversation: %v", err)
	}
	select {
	case h := <-gotHeader:
		if h != "true" {
			t.Fatalf("expected %s=%q on outbound child-conversation request, got %q.",
				csrfHeaderName, "true", h)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server handler was never invoked; request did not reach the callback URL")
	}
}
