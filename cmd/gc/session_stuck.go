package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// sessionStuckReason names why a session whose runtime is up cannot work.
type sessionStuckReason string

const (
	sessionStuckFullWindow sessionStuckReason = "its context window is full"
	sessionStuckQuiet      sessionStuckReason = "it shows no activity"

	// sessionStuckPeekLines covers a pane's prompt box and what stands right above.
	sessionStuckPeekLines = 60
)

// sessionStuck answers whether a running session can still work. It returns "" for
// one that can, and detail completes the reason for a log line. What the runtime
// does not know never counts against the session. It judges only that. A session
// with a full window is handed over by fullWindowLane; when a stalled one is
// restarted is the reconciler's own, opt-in rule.
func sessionStuck(sp runtime.Provider, info sessionpkg.Info, quietLimit time.Duration, clk clock.Clock) (reason sessionStuckReason, detail string) {
	name := strings.TrimSpace(info.SessionNameMetadata)
	// A session with a full window answers each message at once, so it never goes
	// quiet, and no pin or hold makes it able to work. The screen is Claude Code's, so
	// with any other built-in provider those rows are something that it shows.
	if family := sessionProviderFamily(info); family == "claude" || !isBuiltinProvider(family) {
		if screen, err := sp.Peek(name, sessionStuckPeekLines); err == nil && runtime.ContainsContextLimitScreen(screen) {
			return sessionStuckFullWindow, ""
		}
	}
	last, err := sp.GetLastActivity(name)
	if err != nil || last.IsZero() || clk.Now().Sub(last) <= quietLimit || sessionQuietOnPurpose(sp, info, name, clk) {
		return "", ""
	}
	return sessionStuckQuiet, fmt.Sprintf(" since %s (limit %s)", last.UTC().Format(time.RFC3339), quietLimit)
}

func isBuiltinProvider(name string) bool {
	_, ok := config.BuiltinProviders()[name]
	return ok
}

// sessionQuietOnPurpose reports a session that somebody has said may be quiet: it
// is pinned, it announced a long command (gc runtime heartbeat), it asks a person
// something, or a person has it open.
func sessionQuietOnPurpose(sp runtime.Provider, info sessionpkg.Info, name string, clk clock.Clock) bool {
	return strings.TrimSpace(info.PinAwake) == "true" ||
		parseRFC3339OrZero(info.HeldUntil).After(clk.Now()) ||
		pendingInteractionKeepsAwakeInfo(info, sp, name, clk) ||
		sp.IsAttached(name)
}
