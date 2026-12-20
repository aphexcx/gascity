package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
)

const (
	controllerRuntimeLivenessCommandPrefix = "runtime-liveness:"
	// Keep the next poll tick on local probes even after its inter-tick sleep.
	controllerRuntimeLivenessUnavailableTTL = 2 * defaultNudgePollInterval
	controllerRuntimeLivenessDialTimeout    = 500 * time.Millisecond
	controllerRuntimeLivenessWriteTimeout   = 500 * time.Millisecond
	// Allow a full three-second tmux refresh plus socket overhead.
	controllerRuntimeLivenessReadTimeout = 3500 * time.Millisecond
)

type controllerRuntimeLivenessRequest struct {
	Session        string   `json:"session"`
	ProcessNames   []string `json:"process_names,omitempty"`
	RunningOnly    bool     `json:"running_only,omitempty"`
	IncludeGenMeta bool     `json:"include_gen_meta,omitempty"`
}

type controllerRuntimeLivenessReply struct {
	OK                bool   `json:"ok"`
	Running           bool   `json:"running"`
	Alive             bool   `json:"alive"`
	RuntimeSessionID  string `json:"runtime_session_id,omitempty"`
	ContinuationEpoch string `json:"continuation_epoch,omitempty"`
	MetaKnown         bool   `json:"meta_known,omitempty"`
	Unavailable       bool   `json:"unavailable,omitempty"`
	Error             string `json:"error,omitempty"`
}

type runtimePaneIdentityProvider interface {
	SessionPaneIdentity(name string) (string, bool)
}

type cachedRuntimeSessionMeta struct {
	paneIdentity      string
	gtProcessNames    []string
	gtProcessKnown    bool
	runtimeSessionID  string
	continuationEpoch string
	genMetaKnown      bool
}

// controllerRuntimeLivenessServer serves cached runtime liveness and pane-keyed
// generation metadata over the city's controller.sock so detached nudge pollers
// and CLI session listings share the controller's single runtime StateCache
// instead of spawning independent tmux/ps subprocesses per process.
type controllerRuntimeLivenessServer struct {
	runtimeProvider func() runtime.Provider
	mu              sync.RWMutex
	metaCache       map[string]cachedRuntimeSessionMeta
}

func newControllerRuntimeLivenessServer(runtimeProvider func() runtime.Provider) *controllerRuntimeLivenessServer {
	return &controllerRuntimeLivenessServer{
		runtimeProvider: runtimeProvider,
		metaCache:       make(map[string]cachedRuntimeSessionMeta),
	}
}

func (s *controllerRuntimeLivenessServer) handleSocketCmd(conn net.Conn, payload string) {
	var req controllerRuntimeLivenessRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		writeJSONLine(conn, controllerRuntimeLivenessReply{
			Error: fmt.Sprintf("invalid runtime-liveness request: %v", err),
		})
		return
	}
	req.Session = strings.TrimSpace(req.Session)
	if req.Session == "" {
		writeJSONLine(conn, controllerRuntimeLivenessReply{
			Error: "session is required",
		})
		return
	}
	if s == nil || s.runtimeProvider == nil {
		writeJSONLine(conn, controllerRuntimeLivenessReply{
			Error: "runtime provider unavailable",
		})
		return
	}
	sp := s.runtimeProvider()
	if sp == nil {
		writeJSONLine(conn, controllerRuntimeLivenessReply{
			Error: "runtime provider unavailable",
		})
		return
	}
	writeJSONLine(conn, s.observe(sp, req))
}

func (s *controllerRuntimeLivenessServer) observe(sp runtime.Provider, req controllerRuntimeLivenessRequest) controllerRuntimeLivenessReply {
	if req.RunningOnly {
		running := sp.IsRunning(req.Session)
		if !running {
			s.evictSessionMeta(req.Session)
		}
		return controllerRuntimeLivenessReply{
			OK:      true,
			Running: running,
			Alive:   running,
		}
	}

	if idProv, ok := sp.(runtimePaneIdentityProvider); ok {
		paneID, running := idProv.SessionPaneIdentity(req.Session)
		if running {
			return s.observeWithPaneIdentity(sp, req, paneID)
		}
		s.evictSessionMeta(req.Session)
		// On a composite provider (for example auto.Provider), the session may
		// still be live on a secondary backend without a tmux pane. A single
		// IsRunning check covers both backends without extra show-environment
		// probes when the session is absent everywhere.
		if !sp.IsRunning(req.Session) {
			return controllerRuntimeLivenessReply{
				OK:        true,
				Running:   false,
				Alive:     false,
				MetaKnown: true,
			}
		}
	}

	liveness, err := runtime.ObserveLivenessWithError(sp, req.Session, req.ProcessNames)
	if err != nil {
		if errors.Is(err, runtime.ErrRuntimeUnavailable) {
			return controllerRuntimeLivenessReply{
				OK:          true,
				Unavailable: true,
				Error:       err.Error(),
			}
		}
		return controllerRuntimeLivenessReply{
			Error: err.Error(),
		}
	}
	reply := controllerRuntimeLivenessReply{
		OK:      true,
		Running: liveness.Running,
		Alive:   liveness.Alive,
	}
	if !liveness.Running {
		s.evictSessionMeta(req.Session)
		reply.MetaKnown = true
		return reply
	}
	if req.IncludeGenMeta {
		sessID, epoch, known, unavailable, metaErr := readSessionGenMeta(sp, req.Session)
		if unavailable {
			return controllerRuntimeLivenessReply{
				OK:          true,
				Unavailable: true,
				Error:       metaErr.Error(),
			}
		}
		reply.RuntimeSessionID = sessID
		reply.ContinuationEpoch = epoch
		reply.MetaKnown = known
	}
	return reply
}

func (s *controllerRuntimeLivenessServer) observeWithPaneIdentity(sp runtime.Provider, req controllerRuntimeLivenessRequest, paneID string) controllerRuntimeLivenessReply {
	needGTProcess := len(cleanProcessNames(req.ProcessNames)) == 0
	meta, unavailable, metaErr := s.getOrLoadSessionMeta(sp, req.Session, paneID, needGTProcess, req.IncludeGenMeta)
	if unavailable {
		return controllerRuntimeLivenessReply{
			OK:          true,
			Unavailable: true,
			Error:       metaErr.Error(),
		}
	}
	processNames := cleanProcessNames(req.ProcessNames)
	if len(processNames) == 0 {
		processNames = meta.gtProcessNames
	}
	alive := true
	if len(processNames) > 0 {
		alive = sp.ProcessAlive(req.Session, processNames)
	}
	return controllerRuntimeLivenessReply{
		OK:                true,
		Running:           true,
		Alive:             alive,
		RuntimeSessionID:  meta.runtimeSessionID,
		ContinuationEpoch: meta.continuationEpoch,
		MetaKnown:         meta.genMetaKnown,
	}
}

func (s *controllerRuntimeLivenessServer) evictSessionMeta(sessionName string) {
	s.mu.Lock()
	delete(s.metaCache, sessionName)
	s.mu.Unlock()
}

func (s *controllerRuntimeLivenessServer) getOrLoadSessionMeta(
	sp runtime.Provider,
	sessionName, paneID string,
	needGTProcess, needGenMeta bool,
) (cachedRuntimeSessionMeta, bool, error) {
	s.mu.RLock()
	cached, ok := s.metaCache[sessionName]
	s.mu.RUnlock()

	if ok && cached.paneIdentity == paneID &&
		(!needGTProcess || cached.gtProcessKnown) &&
		(!needGenMeta || cached.genMetaKnown) {
		return cached, false, nil
	}

	next := cached
	if !ok || next.paneIdentity != paneID {
		next = cachedRuntimeSessionMeta{paneIdentity: paneID}
	}

	if needGTProcess && !next.gtProcessKnown {
		raw, err := sp.GetMeta(sessionName, "GT_PROCESS_NAMES")
		if err == nil || runtime.IsSessionGone(err) {
			next.gtProcessNames = cleanProcessNames(strings.Split(raw, ","))
			next.gtProcessKnown = true
		}
	}

	if needGenMeta && !next.genMetaKnown {
		sessID, epoch, known, unavailable, err := readSessionGenMeta(sp, sessionName)
		if unavailable {
			return cachedRuntimeSessionMeta{}, true, err
		}
		if known {
			next.runtimeSessionID = sessID
			next.continuationEpoch = epoch
			next.genMetaKnown = true
		}
	}

	s.mu.Lock()
	if cur, exists := s.metaCache[sessionName]; exists && cur.paneIdentity == paneID {
		if !next.gtProcessKnown && cur.gtProcessKnown {
			next.gtProcessNames = cur.gtProcessNames
			next.gtProcessKnown = true
		}
		if !next.genMetaKnown && cur.genMetaKnown {
			next.runtimeSessionID = cur.runtimeSessionID
			next.continuationEpoch = cur.continuationEpoch
			next.genMetaKnown = true
		}
	}
	s.metaCache[sessionName] = next
	s.mu.Unlock()
	return next, false, nil
}

func readSessionGenMeta(sp runtime.Provider, sessionName string) (sessionID, epoch string, known, unavailable bool, err error) {
	rawID, errID := sp.GetMeta(sessionName, "GC_SESSION_ID")
	if errID != nil && !runtime.IsSessionGone(errID) {
		if errors.Is(errID, runtime.ErrRuntimeUnavailable) {
			return "", "", false, true, errID
		}
		return "", "", false, false, errID
	}
	rawEpoch, errEpoch := sp.GetMeta(sessionName, "GC_CONTINUATION_EPOCH")
	if errEpoch != nil && !runtime.IsSessionGone(errEpoch) {
		if errors.Is(errEpoch, runtime.ErrRuntimeUnavailable) {
			return "", "", false, true, errEpoch
		}
		return "", "", false, false, errEpoch
	}
	return strings.TrimSpace(rawID), strings.TrimSpace(rawEpoch), true, false, nil
}

func cleanProcessNames(names []string) []string {
	var out []string
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// controllerRuntimeLivenessProvider wraps a local runtime.Provider for
// read-only liveness observation, preferring the city controller's shared
// StateCache over controller.sock and falling back to the wrapped provider
// whenever the controller socket is unreachable or unsupported.
//
// Do not pass this wrapper into delivery paths that type-assert optional
// provider interfaces such as NudgeVouchingProvider or IdleWaitProvider; keep
// the unwrapped provider for delivery.
type controllerRuntimeLivenessProvider struct {
	runtime.Provider
	cityPath         string
	unavailableUntil atomic.Int64
}

func newControllerRuntimeLivenessProvider(cityPath string, inner runtime.Provider) runtime.Provider {
	if strings.TrimSpace(cityPath) == "" || inner == nil {
		return inner
	}
	if _, already := inner.(*controllerRuntimeLivenessProvider); already {
		return inner
	}
	return &controllerRuntimeLivenessProvider{
		Provider: inner,
		cityPath: cityPath,
	}
}

var sendControllerRuntimeLivenessCommand = sendControllerCommandWithTimeouts

func (p *controllerRuntimeLivenessProvider) query(req controllerRuntimeLivenessRequest) (controllerRuntimeLivenessReply, bool) {
	now := time.Now().UnixNano()
	if until := p.unavailableUntil.Load(); until > now {
		return controllerRuntimeLivenessReply{}, false
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return controllerRuntimeLivenessReply{}, false
	}
	resp, err := sendControllerRuntimeLivenessCommand(
		p.cityPath,
		controllerRuntimeLivenessCommandPrefix+string(payload),
		controllerRuntimeLivenessDialTimeout,
		controllerRuntimeLivenessWriteTimeout,
		controllerRuntimeLivenessReadTimeout,
	)
	if err != nil {
		var netErr net.Error
		// Older controllers close the socket on an unknown liveness command.
		if errors.Is(err, errControllerUnavailable) ||
			(errors.Is(err, errControllerUnresponsive) && errors.Is(err, io.ErrUnexpectedEOF)) ||
			(errors.As(err, &netErr) && netErr.Timeout()) {
			p.unavailableUntil.Store(time.Now().Add(controllerRuntimeLivenessUnavailableTTL).UnixNano())
		}
		return controllerRuntimeLivenessReply{}, false
	}
	var reply controllerRuntimeLivenessReply
	if err := json.Unmarshal(resp, &reply); err != nil || !reply.OK {
		return controllerRuntimeLivenessReply{}, false
	}
	p.unavailableUntil.Store(0)
	return reply, true
}

func (p *controllerRuntimeLivenessProvider) IsRunning(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	if reply, ok := p.query(controllerRuntimeLivenessRequest{
		Session:     name,
		RunningOnly: true,
	}); ok && !reply.Unavailable {
		return reply.Running
	}
	return p.Provider.IsRunning(name)
}

func (p *controllerRuntimeLivenessProvider) ProcessAlive(name string, processNames []string) bool {
	if len(cleanProcessNames(processNames)) == 0 {
		return true
	}
	if reply, ok := p.query(controllerRuntimeLivenessRequest{
		Session:      name,
		ProcessNames: processNames,
	}); ok && !reply.Unavailable {
		return reply.Alive
	}
	return p.Provider.ProcessAlive(name, processNames)
}

func (p *controllerRuntimeLivenessProvider) ObserveLiveness(name string, processNames []string) runtime.Liveness {
	if strings.TrimSpace(name) == "" {
		return runtime.Liveness{}
	}
	if reply, ok := p.query(controllerRuntimeLivenessRequest{
		Session:      name,
		ProcessNames: processNames,
	}); ok && !reply.Unavailable {
		return runtime.Liveness{
			Running: reply.Running,
			Alive:   reply.Alive,
		}
	}
	return runtime.ObserveLiveness(p.Provider, name, processNames)
}

func (p *controllerRuntimeLivenessProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if strings.TrimSpace(name) == "" {
		return runtime.Liveness{}, nil
	}
	if reply, ok := p.query(controllerRuntimeLivenessRequest{
		Session:      name,
		ProcessNames: processNames,
	}); ok {
		if reply.Unavailable {
			return runtime.Liveness{}, fmt.Errorf("observing liveness for %q via controller: %w", name, runtime.ErrRuntimeUnavailable)
		}
		return runtime.Liveness{
			Running: reply.Running,
			Alive:   reply.Alive,
		}, nil
	}
	return runtime.ObserveLivenessWithError(p.Provider, name, processNames)
}

func (p *controllerRuntimeLivenessProvider) RouteACP(name string) {
	if router, ok := p.Provider.(interface{ RouteACP(string) }); ok {
		router.RouteACP(name)
	}
}

func (p *controllerRuntimeLivenessProvider) SleepCapability(name string) runtime.SessionSleepCapability {
	if scp, ok := p.Provider.(runtime.SleepCapabilityProvider); ok {
		return scp.SleepCapability(name)
	}
	return runtime.SessionSleepCapabilityDisabled
}

// tryObserveNudgeTargetViaController handles idle (storeless) liveness +
// generation-fence checks through the city controller's shared snapshot so
// detached nudge pollers execute zero direct tmux/ps probes while the
// controller socket is answering.
func tryObserveNudgeTargetViaController(target nudgeTarget, sp runtime.Provider) (worker.LiveObservation, bool, error) {
	cp, ok := sp.(*controllerRuntimeLivenessProvider)
	if !ok || strings.TrimSpace(target.sessionName) == "" {
		return worker.LiveObservation{}, false, nil
	}
	var processNames []string
	if target.resolved != nil {
		processNames = target.resolved.ProcessNames
	}
	needGenMeta := target.sessionID != "" || target.continuationEpoch != ""
	reply, answered := cp.query(controllerRuntimeLivenessRequest{
		Session:        target.sessionName,
		ProcessNames:   processNames,
		IncludeGenMeta: needGenMeta,
	})
	if !answered {
		return worker.LiveObservation{}, false, nil
	}
	if reply.Unavailable {
		return worker.LiveObservation{}, true, fmt.Errorf("observing %q via controller: %w", target.sessionName, runtime.ErrRuntimeUnavailable)
	}
	obs := worker.LiveObservation{
		Running:          reply.Running,
		Alive:            reply.Alive,
		RuntimeSessionID: reply.RuntimeSessionID,
		SessionName:      target.sessionName,
	}
	if !obs.Running {
		return obs, true, nil
	}
	if !needGenMeta {
		return obs, true, nil
	}
	if reply.MetaKnown {
		if target.sessionID != "" && reply.RuntimeSessionID != "" && reply.RuntimeSessionID != target.sessionID {
			obs.Running = false
			obs.Alive = false
			return obs, true, nil
		}
		if target.continuationEpoch != "" && reply.ContinuationEpoch != "" && reply.ContinuationEpoch != target.continuationEpoch {
			obs.Running = false
			obs.Alive = false
			return obs, true, nil
		}
		return obs, true, nil
	}
	fenced, err := applyNudgeTargetGenerationFence(target, obs, sp)
	return fenced, true, err
}
