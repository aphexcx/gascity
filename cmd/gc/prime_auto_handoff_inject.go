package main

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

type primeHookContextInjection struct {
	text          string
	afterDelivery func()
	// short is text with the held step cut to its pointer, for a step that would
	// push the mail behind it out of what the model is shown. It is empty when
	// nothing needs that room.
	short string
}

// behind returns the context as it goes out behind the output before: short when
// the model is shown all of that, but not all of text.
func (i primeHookContextInjection) behind(before string) string {
	whole := func(text string) bool {
		total := hookTextLen(before) + hookTextLen(text)
		return hookTextShown(total, total)
	}
	if i.short != "" && !whole(i.text) && whole(i.short) {
		return i.short
	}
	return i.text
}

// primeHookContextSuffix builds the single provider-hook context owned by gc
// prime. A managed SessionStart receives durable auto-handoff mail here because
// a recycled successor can otherwise idle before any UserPromptSubmit hook.
//
// consumeHandoff gates only the destructive archive: preview callers (--json)
// still render the exact text the hook would emit, but must not consume the
// durable mail out from under the real SessionStart invocation.
func primeHookContextSuffix(cityPath string, hookMode bool, hookContext primeHookContext, stderr io.Writer, consumeHandoff bool) primeHookContextInjection {
	if !hookMode {
		return primeHookContextInjection{}
	}
	// Full active-step reminder at prime; when hook_text="new" is active on
	// Claude SessionStart, tag and seed .step.json (inject_shown_step.go).
	injection := preparePrimeStepInjection(cityPath, hookContext, consumeHandoff)
	if primeHookSessionStart(hookContext) {
		own := readPrimeOwnMail(cityPath, stderr)
		autoHandoff, autoHandoffIDs := sessionStartAutoHandoffInjection(own, stderr)
		injection.text += autoHandoff.text
		if consumeHandoff {
			archive := autoHandoff.afterDelivery
			if archive != nil && hookTextLimited(cityPath) {
				// Mail the model was not shown stays unread, for the prompts'
				// mail hook to show or count. The hook context ends the output,
				// and what follows the handoff is the same in text and in short,
				// so its end places the handoff in either.
				measure := hookTextLen
				if injectShownEnabled(cityPath) {
					measure = func(text string) int { return len(text) }
				}
				end := len(injection.text)
				archive = func() {
					total := measure(hookOutput(injection.text))
					if hookTextShown(total-measure(injection.text[end:]), total) {
						autoHandoff.afterDelivery()
					}
				}
			}
			injection.afterDelivery = chainHookAfterDelivery(injection.afterDelivery, archive)
		}
		// dip-bj7pgj: an autonomous/promptless restart runs this SessionStart
		// hook but never the UserPromptSubmit mail hook, so also surface ordinary
		// unread mail here so such a wake is not blind to it (including a
		// priority:1 message that was not sent as an auto-handoff). This block is
		// READ-ONLY — it never archives, so it can never consume/hide a message —
		// and it excludes the auto-handoff messages already rendered above so a
		// beadmail-backed ordinary provider does not double-render them.
		unreadMail := primeUnreadMailHookInjection(cityPath, hookContext, own, autoHandoffIDs, consumeHandoff)
		injection.text += unreadMail.text
		injection.afterDelivery = chainHookAfterDelivery(injection.afterDelivery, unreadMail.afterDelivery)
		if startupMail := autoHandoff.text + unreadMail.text; startupMail == "" {
			injection.short = ""
		} else if injection.short != "" {
			injection.short += startupMail
		}
	}
	return injection
}

// primeInjectMailContent returns the unread-mail <system-reminder> block that
// `gc mail check --inject` produces for the current agent, or "" when there is
// no unread mail or the read fails. It is defense-in-depth for the promptless-
// wake gap (gastownhall/gascity dip-bj7pgj): an autonomous/promptless restart
// runs the SessionStart prime hook but NOT the UserPromptSubmit mail hook, so
// without it such a wake starts blind to unread mail — including priority:1
// restart handoffs. It is the standalone (no-exclusion) form of the ordinary-
// mail injection folded into the SessionStart hook context; see
// primeUnreadMailInjection.
func primeInjectMailContent() string {
	return primeUnreadMailInjection(nil)
}

// primeUnreadMailInjection renders the current agent's ordinary unread mail as a
// priority-sorted <system-reminder> block (the same shape the check path emits),
// excluding any message IDs in skip — the auto-handoff messages already rendered
// by sessionStartAutoHandoffInjection, so a beadmail-backed ordinary provider
// does not double-render them. It is READ-ONLY: unlike the check path it never
// archives/mutates mail (so the SessionStart preview cannot consume/hide a
// message), and any error degrades silently to "" so a prime is never blocked.
func primeUnreadMailInjection(skip map[string]bool) string {
	return primeUnreadMailHookInjection("", primeHookContext{}, nil, skip, false).text
}

func primeUnreadMailHookInjection(cityPath string, hookContext primeHookContext, own *primeOwnMail, skip map[string]bool, recordPending bool) primeHookContextInjection {
	messages := primeUnreadMailMessages(own)
	if len(skip) > 0 {
		kept := make([]mail.Message, 0, len(messages))
		for _, m := range messages {
			if !skip[m.ID] {
				kept = append(kept, m)
			}
		}
		messages = kept
	}
	if len(messages) == 0 {
		return primeHookContextInjection{}
	}
	if cityPath == "" {
		return primeHookContextInjection{text: formatInjectOutput(messages)}
	}
	return preparePrimeUnreadMailInjection(cityPath, hookContext, messages, recordPending)
}

// primeUnreadMailMessages returns the current agent's unread ordinary mail via
// the configured city mail provider, using the same identity candidates as the
// check path (GC_SESSION_ID/GC_ALIAS/GC_AGENT via defaultMailIdentityCandidates)
// but resolved by the provider's own recipient routing rather than by
// resolveMailTargetsWithConfig — so this reads the union of those candidates,
// not the first-resolving target. It is read-only and returns nil on any error.
func primeUnreadMailMessages(own *primeOwnMail) []mail.Message {
	if own != nil && !isStorelessMailProvider() {
		return own.open.Unread()
	}
	mp, _ := openCityMailProvider(io.Discard, "gc prime")
	if mp == nil {
		return nil
	}
	messages, err := collectMailMessages(mp.Check, defaultMailIdentityCandidates())
	if err != nil {
		return nil
	}
	return messages
}

// sessionStartAutoHandoffInjection returns only durable auto-handoff mail for
// the current managed session, along with the set of auto-handoff message IDs it
// rendered (so the ordinary-unread-mail block can dedup against them). It
// intentionally constructs beadmail directly: gc handoff persists this
// continuation class through beadmail regardless of any separately configured
// ordinary-mail provider.
func sessionStartAutoHandoffInjection(own *primeOwnMail, stderr io.Writer) (primeHookContextInjection, map[string]bool) {
	if own != nil {
		return autoHandoffInjection(own.provider, own.open.For(own.routes).AutoHandoffs(), stderr)
	}
	store, cityPath, code := openCityStoreWithPath(io.Discard, "gc prime")
	if store == nil || code != 0 {
		return primeHookContextInjection{}, nil
	}
	cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	msgStore := resolveMailMessagesStore(cliStorageRoutes(cityPath), store, cfg, cityPath, nil)
	sessStore := cliSessionStore(store, cfg, cityPath)
	mp := beadmail.NewWithStores(msgStore, sessStore)
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	target, err := resolveMailTargetsWithConfig(cityPath, cfg, sessStore, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "gc prime: resolving auto-handoff mailbox: %v\n", err) //nolint:errcheck // best-effort hook diagnostics
		return primeHookContextInjection{}, nil
	}
	messages, err := mp.CheckAutoHandoffs(target.recipients)
	if err != nil {
		fmt.Fprintf(stderr, "gc prime: checking auto-handoff mail: %v\n", err) //nolint:errcheck // best-effort hook diagnostics
		return primeHookContextInjection{}, nil
	}
	return autoHandoffInjection(mp, messages, stderr)
}

// primeOwnMail is the open mail a session start shows, read once for both of
// its blocks: the auto handoffs addressed to the session (routes), and the
// ordinary mail of the session and of the agent it runs as.
type primeOwnMail struct {
	provider *beadmail.Provider
	open     *beadmail.RouteMail
	routes   []string
}

// readPrimeOwnMail reads the session's mail by the addresses on its own record.
// It returns nil when that record or the mail cannot be had, and each block
// then reads for itself.
func readPrimeOwnMail(cityPath string, stderr io.Writer) *primeOwnMail {
	if cityPath == "" {
		return nil
	}
	seat, ok, err := readLiveOwnSeat(cityPath)
	if err != nil || !ok {
		return nil
	}
	defer seat.release()
	cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	msgStore := resolveMailMessagesStore(cliStorageRoutes(cityPath), seat.opened, cfg, cityPath, nil)
	own := &primeOwnMail{
		provider: beadmail.NewWithStores(msgStore, seat.sessStore),
		routes:   session.RecipientRoutesFromInfo(seat.info),
	}
	own.open, err = own.provider.OpenRoutes(append(slices.Clone(own.routes), defaultMailIdentityCandidates()...))
	if err != nil {
		fmt.Fprintf(stderr, "gc prime: reading mail: %v\n", err) //nolint:errcheck // best-effort hook diagnostics
		return nil
	}
	return own
}

func autoHandoffInjection(mp mail.Provider, messages []mail.Message, stderr io.Writer) (primeHookContextInjection, map[string]bool) {
	if len(messages) == 0 {
		return primeHookContextInjection{}, nil
	}
	ids := make(map[string]bool, len(messages))
	for _, m := range messages {
		ids[m.ID] = true
	}
	injectedMessages := sortMailByPriority(messages)
	if len(injectedMessages) > mailInjectMaxMessages {
		injectedMessages = injectedMessages[:mailInjectMaxMessages]
	}
	return primeHookContextInjection{
		text: formatInjectOutput(messages),
		afterDelivery: func() {
			archiveInjectedAutoHandoffMessages(mp, injectedMessages, stderr)
		},
	}, ids
}
