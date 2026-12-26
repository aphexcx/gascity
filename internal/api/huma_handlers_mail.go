package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
)

// mailReadDeadline is shorter than the API client's 10s timeout so typed
// store_slow problem details can reach the CLI before transport timeout.
var mailReadDeadline = 8 * time.Second

type mailReadTimeoutError struct {
	d time.Duration
}

func (e *mailReadTimeoutError) Error() string {
	return fmt.Sprintf("%s: mail read timed out after %s", StoreSlowErrorCode, e.d)
}

type mailReadResult[T any] struct {
	value T
	err   error
}

type mailReadCounts struct {
	Total  int
	Unread int
}

type mailGetResult struct {
	Message mail.Message
	Rig     string
	Found   bool
}

type mailProviderReadResult[T any] struct {
	name  string
	value T
	err   error
}

// withMailReadDeadline bounds mail store reads whose provider interface has
// no context parameter. If the deadline fires, the provider goroutine may keep
// running until the store call returns; its result is discarded through the
// buffered channel.
func withMailReadDeadline[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	deadline := mailReadDeadline
	if deadline <= 0 {
		return fn()
	}
	ch := make(chan mailReadResult[T], 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				ch <- mailReadResult[T]{err: fmt.Errorf("mail provider read panicked: %v", recovered)}
			}
		}()
		value, err := fn()
		ch <- mailReadResult[T]{value: value, err: err}
	}()
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.value, res.err
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-timer.C:
		return zero, &mailReadTimeoutError{d: deadline}
	}
}

// withMailProviderReadDeadline runs aggregate provider reads under one shared
// deadline, keeping all-rig API responses inside the API client's timeout.
func withMailProviderReadDeadline[T any](ctx context.Context, providers map[string]mail.Provider, fn func(mail.Provider) (T, error)) []mailProviderReadResult[T] {
	names := sortedProviderNames(providers)
	if len(names) == 0 {
		return nil
	}

	ch := make(chan mailProviderReadResult[T], len(names))
	for _, name := range names {
		name := name
		provider := providers[name]
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					ch <- mailProviderReadResult[T]{name: name, err: fmt.Errorf("mail provider read panicked: %v", recovered)}
				}
			}()
			value, err := fn(provider)
			ch <- mailProviderReadResult[T]{name: name, value: value, err: err}
		}()
	}

	results := make(map[string]mailReadResult[T], len(names))
	pending := make(map[string]struct{}, len(names))
	for _, name := range names {
		pending[name] = struct{}{}
	}

	deadline := mailReadDeadline
	var timer *time.Timer
	var timeout <-chan time.Time
	if deadline > 0 {
		timer = time.NewTimer(deadline)
		defer timer.Stop()
		timeout = timer.C
	}

	for len(pending) > 0 {
		select {
		case res := <-ch:
			if _, ok := pending[res.name]; !ok {
				continue
			}
			delete(pending, res.name)
			results[res.name] = mailReadResult[T]{value: res.value, err: res.err}
		case <-ctx.Done():
			var zero T
			for _, name := range names {
				if _, ok := pending[name]; ok {
					results[name] = mailReadResult[T]{value: zero, err: ctx.Err()}
				}
			}
			return orderedMailProviderReadResults(names, results)
		case <-timeout:
			var zero T
			for _, name := range names {
				if _, ok := pending[name]; ok {
					results[name] = mailReadResult[T]{value: zero, err: &mailReadTimeoutError{d: deadline}}
				}
			}
			return orderedMailProviderReadResults(names, results)
		}
	}

	return orderedMailProviderReadResults(names, results)
}

func orderedMailProviderReadResults[T any](names []string, results map[string]mailReadResult[T]) []mailProviderReadResult[T] {
	ordered := make([]mailProviderReadResult[T], 0, len(names))
	for _, name := range names {
		res := results[name]
		ordered = append(ordered, mailProviderReadResult[T]{name: name, value: res.value, err: res.err})
	}
	return ordered
}

func mailReadAPIError(err error) error {
	var timeoutErr *mailReadTimeoutError
	if errors.As(err, &timeoutErr) {
		return apierr.ServiceUnavailable.Msg(timeoutErr.Error())
	}
	return apierr.Internal.Msg(err.Error())
}

func allMailProvidersFailedError(partialErrs []string, storeSlow bool) error {
	detail := "all mail providers failed: " + strings.Join(partialErrs, "; ")
	if storeSlow {
		detail = "store_slow: " + detail
	}
	return apierr.ServiceUnavailable.Msg(detail)
}

// mailKeysetBody assembles a mail list page: one deterministic
// (created_at DESC, id DESC) total order (within-provider store order is
// nondeterministic), the contiguous page suffix strictly after the keyset
// boundary, and a continuation cursor whenever the response is truncated —
// cursor-less requests previously truncated silently, making the remainder
// unfetchable (the #3208 defect class the bead list already fixed).
func mailKeysetBody(msgs []mail.Message, seek *keysetKey, limit int, partial bool, partialErrs []string) MailListBody {
	msgKey := func(m mail.Message) keysetKey { return keysetKey{CreatedAt: m.CreatedAt, ID: m.ID} }
	sortKeysetDesc(msgs, msgKey)
	page, total, hasMore := resolveKeysetPage(msgs, msgKey, seek, limit)
	next := mintKeysetNextCursor(page, msgKey, hasMore)
	if page == nil {
		page = []mail.Message{}
	}
	return MailListBody{Items: page, Total: total, NextCursor: next, Partial: partial, PartialErrors: partialErrs}
}

// humaHandleMailList is the Huma-typed handler for GET /v0/mail.
func (s *Server) humaHandleMailList(ctx context.Context, input *MailListInput) (*MailListOutput, error) {
	bp := input.toBlockingParams()
	if bp.isBlocking() {
		waitForChange(ctx, s.state.EventProvider(), bp)
	}

	cityStore := s.state.CityBeadStore()
	if err := cacheLiveOr503(cityStore); err != nil {
		return nil, err
	}

	limit := defaultPaginationLimit
	if input.Limit > 0 {
		limit = input.Limit
		if limit > maxPaginationLimit {
			limit = maxPaginationLimit
		}
	}
	seek, err := keysetSeek(input.Cursor)
	if err != nil {
		return nil, err
	}

	agents := s.resolveMailQueryRecipientsWithContext(ctx, input.Agent)
	status := input.Status
	rig := input.Rig
	index := s.latestIndex()
	cacheAge := cacheAgeSeconds(cityStore)

	switch status {
	case "", "unread":
		if rig != "" {
			mp := s.state.MailProvider(rig)
			if mp == nil {
				return &MailListOutput{
					Index:     index,
					CacheAgeS: cacheAge,
					Body:      MailListBody{Items: []mail.Message{}, Total: 0},
				}, nil
			}
			msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
				return mailInboxForRecipients(mp, agents)
			})
			if err != nil {
				return nil, mailReadAPIError(err)
			}
			if msgs == nil {
				msgs = []mail.Message{}
			}
			msgs = tagRig(msgs, rig)
			return &MailListOutput{
				Index:     index,
				CacheAgeS: cacheAge,
				Body:      mailKeysetBody(msgs, seek, limit, false, nil),
			}, nil
		}

		providers := s.state.MailProviders()
		var allMsgs []mail.Message
		var partialErrs []string
		partialStoreSlow := false
		for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
			return mailInboxForRecipients(provider, agents)
		}) {
			if res.err != nil {
				var timeoutErr *mailReadTimeoutError
				partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
				partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
				continue
			}
			allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
		}
		if len(partialErrs) == len(providers) && len(providers) > 0 {
			return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
		}
		if allMsgs == nil {
			allMsgs = []mail.Message{}
		}
		return &MailListOutput{
			Index:     index,
			CacheAgeS: cacheAge,
			Body:      mailKeysetBody(allMsgs, seek, limit, len(partialErrs) > 0, partialErrs),
		}, nil

	case "all":
		if rig != "" {
			mp := s.state.MailProvider(rig)
			if mp == nil {
				return &MailListOutput{
					Index:     index,
					CacheAgeS: cacheAge,
					Body:      MailListBody{Items: []mail.Message{}, Total: 0},
				}, nil
			}
			msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
				return mailAllForRecipients(mp, agents)
			})
			if err != nil {
				return nil, mailReadAPIError(err)
			}
			if msgs == nil {
				msgs = []mail.Message{}
			}
			msgs = tagRig(msgs, rig)
			return &MailListOutput{
				Index:     index,
				CacheAgeS: cacheAge,
				Body:      mailKeysetBody(msgs, seek, limit, false, nil),
			}, nil
		}

		providers := s.state.MailProviders()
		var allMsgs []mail.Message
		var partialErrs []string
		partialStoreSlow := false
		for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
			return mailAllForRecipients(provider, agents)
		}) {
			if res.err != nil {
				var timeoutErr *mailReadTimeoutError
				partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
				partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
				continue
			}
			allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
		}
		if len(partialErrs) == len(providers) && len(providers) > 0 {
			return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
		}
		if allMsgs == nil {
			allMsgs = []mail.Message{}
		}
		return &MailListOutput{
			Index:     index,
			CacheAgeS: cacheAge,
			Body:      mailKeysetBody(allMsgs, seek, limit, len(partialErrs) > 0, partialErrs),
		}, nil

	default:
		return nil, apierr.InvalidRequest.Msg("unsupported status filter: " + status + "; supported: unread, all")
	}
}

// humaHandleMailGet is the Huma-typed handler for GET /v0/mail/{id}.
func (s *Server) humaHandleMailGet(ctx context.Context, input *MailGetInput) (*IndexOutput[mail.Message], error) {
	cityStore := s.state.CityBeadStore()
	if err := cacheLiveOr503(cityStore); err != nil {
		return nil, err
	}
	id := input.ID
	rig := input.Rig
	result, err := withMailReadDeadline(ctx, func() (mailGetResult, error) {
		mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
		if err != nil {
			return mailGetResult{}, err
		}
		if mp == nil {
			return mailGetResult{}, nil
		}
		msg, err := mp.Get(id)
		if err != nil {
			return mailGetResult{}, err
		}
		return mailGetResult{Message: msg, Rig: resolvedRig, Found: true}, nil
	})
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return nil, apierr.MailNotFound.Msg(err.Error())
		}
		return nil, mailReadAPIError(err)
	}
	if !result.Found {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	result.Message.Rig = result.Rig
	return &IndexOutput[mail.Message]{
		Index:     s.latestIndex(),
		CacheAgeS: cacheAgeSeconds(cityStore),
		Body:      result.Message,
	}, nil
}

// humaHandleMailSend is the Huma-typed handler for POST /v0/mail.
// Body validation (To and Subject required, minLength:"1") is enforced by
// the framework from MailSendInput's struct tags. A delivery whose sender the
// stamp refuses is answered before the recipient is looked up, any provider
// is asked or its Idempotency-Key is taken.
func (s *Server) humaHandleMailSend(ctx context.Context, input *MailSendInput) (*IndexOutput[MailSendResult], error) {
	if kid := deliveringKid(ctx); kid != "" {
		if _, err := mail.DeliveredSender(kid, input.Body.From); err != nil {
			return nil, deliveredSenderError(err)
		}
	}
	resolved, resolveErr := s.resolveMailSendRecipientWithContext(ctx, input.Body.To)
	if resolveErr != nil {
		return nil, mailRecipientError(resolveErr)
	}

	mp := s.findMailProvider(input.Body.Rig)
	if mp == nil {
		return nil, apierr.InvalidRequest.Msg("no mail provider available")
	}

	idemPath, idemKey := "/v0/mail", input.IdempotencyKey
	if kid := deliveringKid(ctx); kid != "" && idemKey != "" {
		filing, err := mail.DeliveryFilingKey(kid, idemKey)
		if err != nil {
			return nil, apierr.Internal.Msg(err.Error())
		}
		idemPath, idemKey = mailDeliveryIdempotencyPath, filing
	}
	msg, err := withIdempotency(s.idem, idemPath, idemKey, input.Body,
		func() (MailSendResult, error) {
			sent, sendErr := s.fileMail(ctx, mp, input)
			if sendErr != nil {
				return MailSendResult{}, sendErr
			}
			result := MailSendResult{Message: sent}
			if input.Body.Notify {
				if policy, ok := s.state.(ListedMailNotifier); ok {
					if listed, notified := policy.NotifyListedMail(sent, verifiedWriteKid(ctx)); listed {
						result.Notified = &notified
						return result, nil
					}
				}
				accepted := false
				if notifier, ok := s.state.(MailNotifier); ok && resolved != "human" {
					if err := notifier.NotifyMail(resolved, sent.ID); err != nil {
						log.Printf("api: notifying recipient of mail %q: %v", sent.ID, err)
					} else {
						accepted = true
					}
				}
				result.Notified = &accepted
			}
			return result, nil
		})
	if err != nil {
		return nil, err
	}

	return &IndexOutput[MailSendResult]{
		Index: s.latestIndex(),
		Body:  msg,
	}, nil
}

// mailRecipientError answers a failure to resolve a mail's recipient. An
// address the city has no recipient for, or one that names more than one, is
// the request's fault and answers 400. Any other failure is not, chiefly a
// store the recipient is looked up in that cannot be read: it answers 503,
// so the sender can file the same mail again later.
func mailRecipientError(err error) error {
	switch {
	case errors.Is(err, errMailNoBeadStore),
		errors.Is(err, session.ErrSessionNotFound),
		errors.Is(err, session.ErrAmbiguous),
		errors.Is(err, errConfiguredNamedSessionConflict):
		return apierr.InvalidRequest.Msg(err.Error())
	}
	return apierr.StoreUnavailable.Msg(err.Error())
}

// deliveredSenderError answers a delivered sender the stamp refuses. A name
// that is not ordinary segments joined by slashes is the request's fault and
// answers 400; a key id the gate verified that cannot head a sender is not.
func deliveredSenderError(err error) error {
	if errors.Is(err, mail.ErrDeliveredSenderName) {
		return apierr.InvalidRequest.Msg(err.Error())
	}
	return apierr.Internal.Msg(err.Error())
}

// mailDeliveryIdempotencyPath scopes the replay cache of deliveries. The
// cache key is "POST:" + path + ":" + key, so a delivery's begins
// "POST:/v0/mail#delivery:" and no other send, reply or endpoint can produce
// it: their paths are fixed and none continues "/v0/mail" with "#".
const mailDeliveryIdempotencyPath = "/v0/mail#delivery"

func mailTextError(input *MailSendInput) error {
	if violation := mail.CheckText(input.Body.Subject, input.Body.Body); violation != nil {
		return apierr.ValidationFailed.Msg(violation.Detail)
	}
	return nil
}

// Resolve again at creation time. Recipient and keyed filing errors take
// precedence over text validation for both local sends and deliveries.
func (s *Server) filingRecipient(ctx context.Context, input *MailSendInput) (string, error) {
	to, err := s.resolveMailSendRecipientWithContext(ctx, input.Body.To)
	if err != nil {
		return "", mailRecipientError(err)
	}
	return to, mailTextError(input)
}

func (s *Server) fileMail(ctx context.Context, mp mail.Provider, input *MailSendInput) (mail.Message, error) {
	if kid := deliveringKid(ctx); kid != "" {
		return s.fileDelivery(ctx, mp, kid, input)
	}
	send := func(create func(from, to, subject, body string) (mail.Message, error)) (mail.Message, error) {
		to, err := s.filingRecipient(ctx, input)
		if err != nil {
			return mail.Message{}, err
		}
		return s.recordSentMail(ctx, input.Body.Rig, func() (mail.Message, error) {
			return create(input.Body.From, to, input.Body.Subject, input.Body.Body)
		})
	}
	key := input.IdempotencyKey
	if key == "" {
		return send(mp.Send)
	}
	filer, ok := mp.(mail.FilingProvider)
	if !ok {
		return mail.Message{}, apierr.NotImplemented.Msg("mail provider does not support durable keyed filings")
	}
	bodyHash := hashBody(input.Body)
	return s.fileUnderKey(ctx, key, input,
		func() (mail.Message, bool, error) { return filer.LookupFiling(key, bodyHash) },
		func() (mail.Message, error) {
			return send(func(from, to, subject, body string) (mail.Message, error) {
				return filer.SendFiling(from, to, subject, body, key, bodyHash)
			})
		})
}

// fileDelivery stores a mail a registered city's key delivered, kid being the
// key id the hardened listener's gate verified. The listener writes the
// sender, mail.DeliveredSender(kid, written), and never binds it to a session
// of this city. A provider with the mail.DeliveryProvider capability stores
// the delivery itself, with the key id; one without it is given the stamped
// sender through Send. A delivery sent with an Idempotency-Key is filed under
// that key's own filing key, which needs the capability.
func (s *Server) fileDelivery(ctx context.Context, mp mail.Provider, kid string, input *MailSendInput) (mail.Message, error) {
	from, err := mail.DeliveredSender(kid, input.Body.From)
	if err != nil {
		return mail.Message{}, deliveredSenderError(err)
	}
	deliverer, capable := mp.(mail.DeliveryProvider)
	deliver := func(filingKey, bodyHash string) (mail.Message, error) {
		to, err := s.filingRecipient(ctx, input)
		if err != nil {
			return mail.Message{}, err
		}
		return s.recordSentMail(ctx, input.Body.Rig, func() (mail.Message, error) {
			if !capable {
				return mp.Send(from, to, input.Body.Subject, input.Body.Body)
			}
			return deliverer.Deliver(mail.Delivery{
				KeyID: kid, From: input.Body.From, To: to, Subject: input.Body.Subject, Body: input.Body.Body,
				FilingKey: filingKey, BodyHash: bodyHash,
			})
		})
	}
	if input.IdempotencyKey == "" {
		return deliver("", "")
	}
	if !capable {
		return mail.Message{}, apierr.NotImplemented.Msg("mail provider does not support durable keyed deliveries")
	}
	filing, err := mail.DeliveryFilingKey(kid, input.IdempotencyKey)
	if err != nil {
		return mail.Message{}, apierr.Internal.Msg(err.Error())
	}
	bodyHash := hashBody(input.Body)
	return s.fileUnderKey(ctx, filing, input,
		func() (mail.Message, bool, error) { return deliverer.LookupDelivery(filing, bodyHash) },
		func() (mail.Message, error) { return deliver(filing, bodyHash) })
}

// recordSentMail stores one mail through create and records it: the send
// metric, the rig tag, and the mail-sent event under the stored sender.
func (s *Server) recordSentMail(ctx context.Context, rig string, create func() (mail.Message, error)) (mail.Message, error) {
	msg, err := create()
	telemetry.RecordMailOp(ctx, "send", err)
	if errors.Is(err, syscall.E2BIG) {
		// Older agents keep an unrecognized 400 but discard every 422.
		return mail.Message{}, apierr.InvalidRequest.Msg(mail.StoreSizeDetail)
	}
	if err != nil {
		return mail.Message{}, apierr.Internal.Msg(err.Error())
	}
	msg.Rig = rig
	s.recordMailEvent(events.MailSent, msg.From, msg.ID, msg.Rig, &msg)
	return msg, nil
}

// fileUnderKey returns the mail filed under key when lookup finds it, and
// otherwise files one with create. Separate API processes can miss their
// caches together, so a directory lock serializes probe + create across them.
// The lock is bucketed by key so unrelated sends proceed concurrently without
// leaving a directory for every filing.
func (s *Server) fileUnderKey(ctx context.Context, key string, input *MailSendInput, lookup func() (mail.Message, bool, error), create func() (mail.Message, error)) (mail.Message, error) {
	digest := sha256.Sum256([]byte(key))
	dir := filepath.Join(citylayout.RuntimeDataDir(s.state.CityPath()), "mail-filing", fmt.Sprintf("%02x", digest[0]))
	var msg mail.Message
	err := runtime.WithProviderStateDirLock(dir, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, found, err := lookup()
		if errors.Is(err, mail.ErrFilingMismatch) {
			return apierr.IdempotencyMismatch.Msg("idempotency_mismatch: Idempotency-Key reused with different request body")
		}
		if err != nil {
			return apierr.Internal.Msg(err.Error())
		}
		if found {
			// A durable match may predate the store's text restrictions.
			if err := mailTextError(input); err != nil {
				return err
			}
			msg = stored
			msg.Rig = input.Body.Rig
			return nil
		}
		msg, err = create()
		return err
	})
	return msg, err
}

// humaHandleMailCount is the Huma-typed handler for GET /v0/mail/count.
func (s *Server) humaHandleMailCount(ctx context.Context, input *MailCountInput) (*MailCountOutput, error) {
	cityStore := s.state.CityBeadStore()
	if err := cacheLiveOr503(cityStore); err != nil {
		return nil, err
	}
	agents := s.resolveMailQueryRecipientsWithContext(ctx, input.Agent)
	rig := input.Rig
	cacheAge := cacheAgeSeconds(cityStore)

	if rig != "" {
		mp := s.state.MailProvider(rig)
		if mp == nil {
			resp := &MailCountOutput{CacheAgeS: cacheAge}
			resp.Body.Total = 0
			resp.Body.Unread = 0
			return resp, nil
		}
		counts, err := withMailReadDeadline(ctx, func() (mailReadCounts, error) {
			total, unread, err := mailCountForRecipients(mp, agents)
			return mailReadCounts{Total: total, Unread: unread}, err
		})
		if err != nil {
			return nil, mailReadAPIError(err)
		}
		resp := &MailCountOutput{CacheAgeS: cacheAge}
		resp.Body.Total = counts.Total
		resp.Body.Unread = counts.Unread
		return resp, nil
	}

	// Aggregate across all rigs (deduplicated by provider identity).
	// Fail-open: one bad provider turns into partial_errors, 503 only
	// when every provider fails — matches humaHandleMailList.
	providers := s.state.MailProviders()
	var totalAll, unreadAll int
	var partialErrs []string
	partialStoreSlow := false
	for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) (mailReadCounts, error) {
		total, unread, err := mailCountForRecipients(provider, agents)
		return mailReadCounts{Total: total, Unread: unread}, err
	}) {
		if res.err != nil {
			var timeoutErr *mailReadTimeoutError
			partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
			partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
			continue
		}
		totalAll += res.value.Total
		unreadAll += res.value.Unread
	}
	if len(partialErrs) == len(providers) && len(providers) > 0 {
		return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
	}
	resp := &MailCountOutput{CacheAgeS: cacheAge}
	resp.Body.Total = totalAll
	resp.Body.Unread = unreadAll
	resp.Body.Partial = len(partialErrs) > 0
	resp.Body.PartialErrors = partialErrs
	return resp, nil
}

// humaHandleMailThread is the Huma-typed handler for GET /v0/mail/thread/{id}.
func (s *Server) humaHandleMailThread(ctx context.Context, input *MailThreadInput) (*MailListOutput, error) {
	threadID := input.ID
	rig := input.Rig
	index := s.latestIndex()

	if rig != "" {
		mp := s.state.MailProvider(rig)
		if mp == nil {
			return nil, apierr.RigNotFound.Msg("rig " + rig + " not found")
		}
		msgs, err := withMailReadDeadline(ctx, func() ([]mail.Message, error) {
			return mp.Thread(threadID)
		})
		if err != nil {
			return nil, mailReadAPIError(err)
		}
		if msgs == nil {
			msgs = []mail.Message{}
		}
		msgs = tagRig(msgs, rig)
		return &MailListOutput{
			Index: index,
			Body:  MailListBody{Items: msgs, Total: len(msgs)},
		}, nil
	}

	// Aggregate thread messages across all providers.
	// Fail-open: one bad provider returns partial+errors, 503 only when
	// every provider fails — matches humaHandleMailList.
	providers := s.state.MailProviders()
	var allMsgs []mail.Message
	var partialErrs []string
	partialStoreSlow := false
	for _, res := range withMailProviderReadDeadline(ctx, providers, func(provider mail.Provider) ([]mail.Message, error) {
		return provider.Thread(threadID)
	}) {
		if res.err != nil {
			var timeoutErr *mailReadTimeoutError
			partialStoreSlow = partialStoreSlow || errors.As(res.err, &timeoutErr)
			partialErrs = append(partialErrs, "mail provider "+res.name+": "+res.err.Error())
			continue
		}
		allMsgs = append(allMsgs, tagRig(res.value, res.name)...)
	}
	if len(partialErrs) == len(providers) && len(providers) > 0 {
		return nil, allMailProvidersFailedError(partialErrs, partialStoreSlow)
	}
	if allMsgs == nil {
		allMsgs = []mail.Message{}
	}
	return &MailListOutput{
		Index: index,
		Body:  MailListBody{Items: allMsgs, Total: len(allMsgs), Partial: len(partialErrs) > 0, PartialErrors: partialErrs},
	}, nil
}

// humaHandleMailRead is the Huma-typed handler for POST /v0/mail/{id}/read.
func (s *Server) humaHandleMailRead(ctx context.Context, input *MailReadInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	if err := mp.MarkRead(id); err != nil {
		telemetry.RecordMailOp(ctx, "mark_read", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "mark_read", nil)
	if err := waitForMailReadState(ctx, mp, id, true); err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	s.recordMailEvent(events.MailMarkedRead, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "read"
	return resp, nil
}

// humaHandleMailMarkUnread is the Huma-typed handler for POST /v0/mail/{id}/mark-unread.
func (s *Server) humaHandleMailMarkUnread(ctx context.Context, input *MailMarkUnreadInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		return nil, apierr.MailNotFound.Msg("message " + id + " not found")
	}
	if err := mp.MarkUnread(id); err != nil {
		telemetry.RecordMailOp(ctx, "mark_unread", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "mark_unread", nil)
	if err := waitForMailReadState(ctx, mp, id, false); err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	s.recordMailEvent(events.MailMarkedUnread, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "unread"
	return resp, nil
}

func waitForMailReadState(ctx context.Context, mp mail.Provider, id string, want bool) error {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()

	for {
		msg, err := mp.Get(id)
		if err != nil {
			return err
		}
		if msg.Read == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("mail read state did not become visible")
		case <-tick.C:
		}
	}
}

// humaHandleMailArchive is the Huma-typed handler for POST /v0/mail/{id}/archive.
func (s *Server) humaHandleMailArchive(ctx context.Context, input *MailArchiveInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		// Idempotent: archive removes the bead, so a repeat call finds no
		// owning provider. Matches mail.ErrAlreadyArchived at the CLI/provider layer.
		resp := &OKResponse{}
		resp.Body.Status = "archived"
		return resp, nil
	}
	if err := mp.Archive(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			resp := &OKResponse{}
			resp.Body.Status = "archived"
			return resp, nil
		}
		telemetry.RecordMailOp(ctx, "archive", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "archive", nil)
	s.recordMailEvent(events.MailArchived, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "archived"
	return resp, nil
}

// humaHandleMailReply is the Huma-typed handler for POST /v0/mail/{id}/reply.
func (s *Server) humaHandleMailReply(ctx context.Context, input *MailReplyInput) (*IndexOutput[mail.Message], error) {
	id := input.ID
	rig := input.Rig

	// Idempotency: reply at most once per Idempotency-Key. The message ID is
	// folded into the cache path because it lives in the URL, not the body —
	// the same key + body against two different messages must not collide.
	// PathEscape keeps a crafted ID (%2F-encoded slash) from forging the
	// "/reply:" boundary and aliasing another (id, key) pair's scope. The
	// provider lookup stays INSIDE the closure so a replay still succeeds
	// after the original message was archived (the closure is skipped).
	msg, err := withIdempotency(s.idem, "/v0/mail/"+url.PathEscape(id)+"/reply", input.IdempotencyKey, input.Body,
		func() (mail.Message, error) {
			mp, resolvedRig, mpErr := s.findMailProviderForMessage(id, rig)
			if mpErr != nil {
				return mail.Message{}, apierr.Internal.Msg(mpErr.Error())
			}
			if mp == nil {
				return mail.Message{}, apierr.MailNotFound.Msg("message " + id + " not found")
			}
			if original, getErr := mp.Get(id); getErr == nil {
				if refusal := mail.CheckReplyTo(original.From); refusal != nil {
					return mail.Message{}, apierr.InvalidRequest.Msg(refusal.Error())
				}
			}

			sent, replyErr := mp.Reply(id, input.Body.From, input.Body.Subject, input.Body.Body)
			telemetry.RecordMailOp(ctx, "reply", replyErr)
			if replyErr != nil {
				return mail.Message{}, apierr.Internal.Msg(replyErr.Error())
			}
			sent.Rig = resolvedRig
			s.recordMailEvent(events.MailReplied, sent.From, sent.ID, resolvedRig, &sent)
			return sent, nil
		})
	if err != nil {
		return nil, err
	}

	return &IndexOutput[mail.Message]{
		Index: s.latestIndex(),
		Body:  msg,
	}, nil
}

// humaHandleMailDelete is the Huma-typed handler for DELETE /v0/mail/{id}.
func (s *Server) humaHandleMailDelete(ctx context.Context, input *MailDeleteInput) (*OKResponse, error) {
	id := input.ID
	rig := input.Rig
	mp, resolvedRig, err := s.findMailProviderForMessage(id, rig)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if mp == nil {
		// Idempotent: delete removes the bead, so a repeat call finds no
		// owning provider. Matches mail.ErrAlreadyArchived at the CLI/provider layer.
		resp := &OKResponse{}
		resp.Body.Status = "deleted"
		return resp, nil
	}
	if err := mp.Delete(id); err != nil {
		if errors.Is(err, mail.ErrAlreadyArchived) {
			resp := &OKResponse{}
			resp.Body.Status = "deleted"
			return resp, nil
		}
		telemetry.RecordMailOp(ctx, "delete", err)
		return nil, apierr.Internal.Msg(err.Error())
	}
	telemetry.RecordMailOp(ctx, "delete", nil)
	s.recordMailEvent(events.MailDeleted, "api", id, resolvedRig, nil)
	resp := &OKResponse{}
	resp.Body.Status = "deleted"
	return resp, nil
}
