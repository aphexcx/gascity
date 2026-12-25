package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

func observeProviderSession(sp runtime.Provider, sessionName string, processNames []string) worker.LiveObservation {
	sessionName = strings.TrimSpace(sessionName)
	obs := worker.LiveObservation{SessionName: sessionName}
	if sp == nil || sessionName == "" {
		return obs
	}
	liveness := runtime.ObserveLiveness(sp, sessionName, processNames)
	obs.Running = liveness.Running
	obs.Alive = liveness.Alive
	if suspended, err := sp.GetMeta(sessionName, "suspended"); err == nil && strings.TrimSpace(suspended) == "true" {
		obs.Suspended = true
	}
	if sessionID, err := sp.GetMeta(sessionName, "GC_SESSION_ID"); err == nil {
		obs.RuntimeSessionID = strings.TrimSpace(sessionID)
	}
	if !obs.Running {
		return obs
	}
	obs.Attached = sp.IsAttached(sessionName)
	if lastActive, err := sp.GetLastActivity(sessionName); err == nil && !lastActive.IsZero() {
		last := lastActive
		obs.LastActivity = &last
	}
	return obs
}

type providerSessionResponseHandle struct {
	provider     runtime.Provider
	sessionName  string
	providerName string
	knownRunning *bool
}

func newProviderSessionResponseHandle(sp runtime.Provider, sessionName, providerName string) sessionResponseHandle {
	return newProviderSessionResponseHandleWithKnownRunning(sp, sessionName, providerName, nil)
}

func newProviderSessionResponseHandleWithKnownRunning(sp runtime.Provider, sessionName, providerName string, knownRunning *bool) sessionResponseHandle {
	sessionName = strings.TrimSpace(sessionName)
	if sp == nil || sessionName == "" {
		return nil
	}
	return providerSessionResponseHandle{
		provider:     sp,
		sessionName:  sessionName,
		providerName: strings.TrimSpace(providerName),
		knownRunning: knownRunning,
	}
}

func (h providerSessionResponseHandle) State(context.Context) (worker.State, error) {
	state := worker.State{
		SessionName: h.sessionName,
		Provider:    h.providerName,
	}
	running := false
	if h.knownRunning != nil {
		running = *h.knownRunning
	} else if h.provider != nil {
		running = h.provider.IsRunning(h.sessionName)
	}
	if !running {
		state.Phase = worker.PhaseStopped
		return state, nil
	}
	state.Phase = worker.PhaseReady
	return state, nil
}

func (h providerSessionResponseHandle) Peek(_ context.Context, lines int) (string, error) {
	if h.provider == nil || !h.provider.IsRunning(h.sessionName) {
		return "", fmt.Errorf("%w: %s", session.ErrSessionInactive, h.sessionName)
	}
	return h.provider.Peek(h.sessionName, lines)
}

// renderPaneOutput is used only for terminal fallback text, never provider
// transcript records. Keep LastOutput attributed for the CLI's structured peek.
func renderPaneOutput(output string) string {
	return runtime.RenderPeek(output).Text
}
