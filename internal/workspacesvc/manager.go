package workspacesvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// ErrServiceNotFound is returned when a workspace service lookup by name
// finds no matching entry. Callers dispatch with errors.Is rather than
// substring-matching error messages.
var ErrServiceNotFound = errors.New("workspace service not found")

var errManagerClosed = errors.New("manager is closed")

// Manager owns the lifecycle and status projection for workspace services.
type Manager struct {
	rt  RuntimeContext
	log *log.Logger
	// startProxyProcess builds a proxy_process service's instance.
	startProxyProcess func(context.Context, RuntimeContext, config.Service, Status) (Instance, error)

	// opMu serializes the operations that start, replace, or end instances.
	// Only a Close holds it while it waits for running calls.
	opMu sync.Mutex
	// endings tracks the endings under way. Close waits for them all.
	endings sync.WaitGroup
	// stopWait is canceled when a Close stops waiting for running calls.
	stopWait       context.Context
	cancelStopWait context.CancelFunc
	// mu guards the registry below. It is never held while a service answers
	// a call: a service may call back through the manager before it answers.
	mu                   sync.RWMutex
	entries              map[string]*entry
	outages              map[string]*outage
	closed               bool
	havePublicationCache bool
	lastPublicationRefs  publicationRefs
	lastPublicationError string
}

type entry struct {
	spec   config.Service
	status Status
	inst   Instance
	// calls counts the calls running in inst. Set with it by setInstance.
	calls *callGate
	// restart is set while a Restart waits for the calls running in inst.
	// Until it is unset, that Restart alone ends and replaces inst.
	restart *restartRun
	// nextConstructionRetry is the earliest time Tick may re-attempt
	// construction for this entry when inst is nil. Set by Reload (and
	// failed Tick retries) for proxy_process services whose initial
	// construction failed; ignored when inst is non-nil. Without this
	// retry path, a transient construction failure (e.g. dependency
	// endpoint not yet reachable at boot) leaves the service permanently
	// dead until manual Restart. See gastownhall/gascity#1774.
	nextConstructionRetry time.Time
}

func newEntry(spec config.Service, status Status, inst Instance) *entry {
	e := &entry{spec: spec, status: status}
	e.setInstance(inst)
	return e
}

// setInstance makes inst the running instance, behind a gate of its own.
func (e *entry) setInstance(inst Instance) {
	e.inst = inst
	e.calls = newCallGate()
}

func (e *entry) closeTarget() closeTarget {
	return closeTarget{name: e.spec.Name, inst: e.inst, calls: e.calls, drain: e.drainTimeout()}
}

func (e *entry) drainTimeout() time.Duration {
	return e.spec.DrainTimeoutOr(serviceDrainTimeout)
}

// restartRun is one restart, which every Restart asked for meanwhile joins.
type restartRun struct {
	entry *entry
	// ending is the old instance's, or nil when there was none.
	ending *ending
	// done is closed when the restart is over. err is set before that.
	done chan struct{}
	err  error
}

type publishedServiceSnapshot struct {
	ServiceName string `json:"service_name"`
	Published   bool   `json:"published"`
	Visibility  string `json:"visibility,omitempty"`
	CurrentURL  string `json:"current_url,omitempty"`
	URLVersion  int    `json:"url_version"`
}

type servicePlan struct {
	spec config.Service
	base Status
}

// NewManager creates a service manager bound to one workspace runtime.
func NewManager(rt RuntimeContext) *Manager {
	stopWait, cancelStopWait := context.WithCancel(context.Background())
	return &Manager{
		rt:                rt,
		log:               newServiceLog(rt),
		stopWait:          stopWait,
		cancelStopWait:    cancelStopWait,
		startProxyProcess: newProxyProcessInstance,
		entries:           make(map[string]*entry),
		outages:           make(map[string]*outage),
	}
}

// newServiceLog returns the logger of rt's services.
func newServiceLog(rt RuntimeContext) *log.Logger {
	if w := rt.LogWriter(); w != nil {
		return log.New(w, "", log.LstdFlags)
	}
	return log.Default()
}

// publish makes status the entry's state. The caller holds mu. A service that is
// ready ends its outage here and not at the next pass: a new failure before that
// pass is an outage of its own.
func (m *Manager) publish(e *entry, status Status, now time.Time) {
	e.status = status
	if status.LocalState == "ready" {
		m.endOutage(e.spec.Name, now)
	}
}

// Reload reconciles the manager against the current config snapshot. It returns
// when the instances it replaced or removed are closed, or go on ending in the
// background.
func (m *Manager) Reload() error {
	endings, err := m.reload()
	if err != nil {
		return err
	}
	var firstErr error
	for _, end := range endings {
		if err := end.waitInPlace(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// reload switches the registry to the config snapshot and returns the endings
// of the instances that it no longer routes to.
func (m *Manager) reload() ([]*ending, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, nil
	}
	m.mu.RUnlock()

	cfg := m.rt.Config()
	m.mu.RLock()
	oldEntries := make(map[string]*entry, len(m.entries))
	for name, e := range m.entries {
		oldEntries[name] = e
	}
	m.mu.RUnlock()
	next := make(map[string]*entry, len(cfg.Services))
	plans := make([]servicePlan, 0, len(cfg.Services))
	reused := make(map[string]bool, len(oldEntries))
	now := time.Now().UTC()
	refs := m.currentPublicationRefs()

	for _, svc := range cfg.Services {
		base := baseStatus(m.rt.Config(), m.rt.PublicationConfig(), refs, svc, now)
		stateRoot, err := ensureStateRoot(m.rt.CityPath(), svc)
		base.StateRoot = stateRoot
		if err != nil {
			base.State = "degraded"
			base.LocalState = "config_error"
			base.Reason = err.Error()
		}
		plans = append(plans, servicePlan{spec: svc, base: base})
	}
	if err := writePublishedServiceMetadata(m.rt.CityPath(), statusMapFromPlans(plans)); err != nil {
		return nil, err
	}
	for _, plan := range plans {
		svc := plan.spec
		base := plan.base
		if base.LocalState == "config_error" {
			next[svc.Name] = &entry{spec: svc, status: base}
			continue
		}
		if existing, ok := oldEntries[svc.Name]; ok && existing.inst != nil && reflect.DeepEqual(existing.spec, svc) {
			needsRecreate := svc.KindOrDefault() == "proxy_process" && proxyProcessPublicationContextChanged(existing.status, base)
			if !needsRecreate {
				if existing.restart == nil {
					status := mergeStatus(base, existing.inst.Status())
					m.mu.Lock()
					m.publish(existing, status, now)
					m.mu.Unlock()
				}
				next[svc.Name] = existing
				reused[svc.Name] = true
				continue
			}
			// Recreate proxy processes when publication context changes so the
			// child process sees updated GC_SERVICE_PUBLIC_URL metadata.
			restarted, err := m.startProxyProcess(context.Background(), m.rt, svc, base)
			if err != nil {
				m.log.Printf("workspacesvc: refresh proxy process %s on reload: %v", svc.Name, err)
				next[svc.Name] = existing
				reused[svc.Name] = true
				continue
			}
			next[svc.Name] = newEntry(svc, mergeStatus(base, restarted.Status()), restarted)
			continue
		}

		switch svc.KindOrDefault() {
		case "workflow":
			factory := lookupWorkflowContract(svc.Workflow.Contract)
			if factory == nil {
				base.State = "degraded"
				base.LocalState = "config_error"
				base.Reason = fmt.Sprintf("unsupported workflow contract %q", svc.Workflow.Contract)
				next[svc.Name] = &entry{spec: svc, status: base}
				continue
			}
			inst, err := factory(m.rt, svc)
			if err != nil {
				base.State = "degraded"
				base.LocalState = "config_error"
				base.Reason = err.Error()
				next[svc.Name] = &entry{spec: svc, status: base}
				continue
			}
			next[svc.Name] = newEntry(svc, mergeStatus(base, inst.Status()), inst)
		case "proxy_process":
			inst, err := m.startProxyProcess(context.Background(), m.rt, svc, base)
			if err != nil {
				base.State = "degraded"
				base.LocalState = "config_error"
				base.Reason = err.Error()
				// Schedule a Tick retry rather than leaving the entry
				// permanently nil-inst (gastownhall/gascity#1774).
				next[svc.Name] = &entry{spec: svc, status: base, nextConstructionRetry: now.Add(proxyProcessRestartBackoff)}
				continue
			}
			next[svc.Name] = newEntry(svc, mergeStatus(base, inst.Status()), inst)
		default:
			base.State = "degraded"
			base.LocalState = "config_error"
			base.Reason = fmt.Sprintf("unsupported service kind %q", svc.Kind)
			next[svc.Name] = &entry{spec: svc, status: base}
		}
	}
	m.mu.Lock()
	m.entries = next
	for _, e := range next {
		m.publish(e, e.status, now)
	}
	m.mu.Unlock()

	var endings []*ending
	for name, e := range oldEntries {
		if reused[name] || e.inst == nil || e.restart != nil {
			continue
		}
		target := e.closeTarget()
		if successor, ok := next[name]; ok {
			// This may be the reload that brings the service its drain timeout.
			target.drain = max(target.drain, successor.drainTimeout())
		}
		endings = append(endings, m.startEnding(target))
	}
	return endings, nil
}

// Tick runs one service reconciliation pass and raises the alarms that are due.
// It returns when the instances it replaced are closed, or go on ending in the
// background.
func (m *Manager) Tick(ctx context.Context, now time.Time) {
	endings, alarms := m.tick(ctx, now)
	m.tell(alarms)
	for _, end := range endings {
		if err := end.waitInPlace(); err != nil {
			m.log.Printf("workspacesvc: close proxy process %s after restart: %v", end.target.name, err)
		}
	}
}

// tick runs the pass and returns the endings of the instances it replaced, and
// the alarms that are due.
func (m *Manager) tick(ctx context.Context, now time.Time) ([]*ending, []Alarm) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, nil
	}
	entries := make([]*entry, 0, len(m.entries))
	for _, e := range m.entries {
		entries = append(entries, e)
	}
	m.mu.RUnlock()

	refs := m.currentPublicationRefs()
	var replaced []closeTarget
	for _, e := range entries {
		if e.restart != nil {
			continue
		}
		if e.inst == nil {
			// proxy_process services whose initial construction failed
			// get retried here; without this, a transient boot-order
			// failure (e.g. city not yet running when the proxy tries
			// to register) leaves the service dead until manual
			// Restart. See gastownhall/gascity#1774.
			if e.spec.KindOrDefault() != "proxy_process" {
				continue
			}
			if !e.nextConstructionRetry.IsZero() && now.Before(e.nextConstructionRetry) {
				continue
			}
			base := baseStatus(m.rt.Config(), m.rt.PublicationConfig(), refs, e.spec, now)
			inst, err := m.startProxyProcess(ctx, m.rt, e.spec, base)
			if err != nil {
				m.mu.Lock()
				if cur, ok := m.entries[e.spec.Name]; ok && cur.inst == nil {
					base.State = "degraded"
					base.LocalState = "config_error"
					base.Reason = err.Error()
					cur.status = base
					cur.nextConstructionRetry = now.Add(proxyProcessRestartBackoff)
				}
				m.mu.Unlock()
				continue
			}
			m.mu.Lock()
			cur, ok := m.entries[e.spec.Name]
			if ok && cur.inst == nil {
				cur.setInstance(inst)
				m.publish(cur, mergeStatus(base, inst.Status()), now)
				cur.nextConstructionRetry = time.Time{}
			}
			m.mu.Unlock()
			if !ok || cur.inst != inst {
				// Race: entry was Reloaded out from under us, or another
				// Tick installed an inst first. Close the orphan we just
				// constructed so it doesn't leak.
				if err := inst.Close(); err != nil {
					m.log.Printf("workspacesvc: close orphan proxy process %s after retry race: %v", e.spec.Name, err)
				}
			}
			continue
		}
		base := baseStatus(m.rt.Config(), m.rt.PublicationConfig(), refs, e.spec, now)
		if proxyProcessPublicationContextChanged(e.status, base) {
			restarted, err := m.startProxyProcess(ctx, m.rt, e.spec, base)
			if err != nil {
				m.log.Printf("workspacesvc: refresh proxy process %s on tick: %v", e.spec.Name, err)
				continue
			}
			old := e.closeTarget()
			swapped := false
			m.mu.Lock()
			if cur, ok := m.entries[e.spec.Name]; ok && cur.inst == old.inst {
				cur.setInstance(restarted)
				m.publish(cur, mergeStatus(base, restarted.Status()), now)
				swapped = true
			}
			m.mu.Unlock()
			if !swapped {
				if err := restarted.Close(); err != nil {
					m.log.Printf("workspacesvc: close unreused proxy process %s on tick: %v", e.spec.Name, err)
				}
				continue
			}
			replaced = append(replaced, old)
			continue
		}
		e.inst.Tick(ctx, now)
		status := mergeStatus(base, e.inst.Status())
		m.mu.Lock()
		if cur, ok := m.entries[e.spec.Name]; ok {
			m.publish(cur, status, now)
		}
		m.mu.Unlock()
	}
	_ = m.syncPublishedServiceMetadata()
	endings := make([]*ending, 0, len(replaced))
	for _, target := range replaced {
		endings = append(endings, m.startEnding(target))
	}
	return endings, m.observeOutages(now)
}

// Close closes all runtime service instances, those that a Reload, a Tick, or a
// Restart is still ending included. A call that is running gets its service's
// drain timeout, but never more than serviceDrainTimeout from here on.
func (m *Manager) Close() error {
	giveUp := time.AfterFunc(serviceDrainTimeout, m.cancelStopWait)
	defer giveUp.Stop()

	m.opMu.Lock()
	defer m.opMu.Unlock()

	now := time.Now().UTC()
	closing := make(map[*entry]*ending, len(m.entries))
	m.mu.Lock()
	m.closed = true
	for _, e := range m.entries {
		if e.inst == nil {
			e.status.State = "stopped"
			e.status.LocalState = "stopped"
			e.status.Reason = "service_closed"
			e.status.UpdatedAt = now
			continue
		}
		if e.restart != nil {
			closing[e] = e.restart.ending
		} else {
			closing[e] = m.startEnding(e.closeTarget())
		}
		e.status.State = "stopping"
		e.status.LocalState = "stopping"
		e.status.Reason = "service_closing"
		e.status.UpdatedAt = now
	}
	m.mu.Unlock()

	m.endings.Wait()

	now = time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for e, end := range closing {
		e.status.UpdatedAt = now
		if end.err != nil {
			if firstErr == nil {
				firstErr = end.err
			}
			// The instance stays, so a subsequent Close() call can retry.
			e.status.State = "degraded"
			e.status.LocalState = "close_error"
			e.status.Reason = end.err.Error()
			continue
		}
		e.inst = nil
		e.status.State = "stopped"
		e.status.LocalState = "stopped"
		e.status.Reason = "service_closed"
	}
	return firstErr
}

// List returns all current service statuses sorted by name.
func (m *Manager) List() []Status {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]Status, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, m.shownStatus(e))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ServiceName < out[j].ServiceName
	})
	return out
}

// Get returns one current service status by name.
func (m *Manager) Get(name string) (Status, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	e, ok := m.entries[name]
	if !ok {
		return Status{}, false
	}
	return m.shownStatus(e), true
}

// Restart closes and recreates a single service instance by name. The calls
// running in the old instance get the service's drain timeout first, and new
// ones are refused until the new instance is there. A Restart asked for while
// another one waits joins it.
func (m *Manager) Restart(name string) error {
	run, joined, err := m.beginRestart(name)
	if err != nil {
		return err
	}
	if joined {
		<-run.done
		return run.err
	}
	defer close(run.done)
	if run.ending != nil {
		<-run.ending.done
	}
	run.err = m.finishRestart(name, run.entry)
	return run.err
}

// beginRestart starts to end the service's instance, or returns the restart of
// the service that is under way.
func (m *Manager) beginRestart(name string) (run *restartRun, joined bool, err error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.entries[name]
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrServiceNotFound, name)
	}
	if m.closed {
		return nil, false, errManagerClosed
	}
	if e.restart != nil {
		return e.restart, true, nil
	}
	run = &restartRun{entry: e, done: make(chan struct{})}
	if e.inst != nil {
		run.ending = m.startEnding(e.closeTarget())
		e.status.State = "stopping"
		e.status.LocalState = "stopping"
		e.status.Reason = "service_restarting"
		e.status.UpdatedAt = time.Now().UTC()
	}
	e.restart = run
	return run, false, nil
}

// finishRestart builds the new instance of e, whose old one is closed. A Close
// or a Reload may have come in between.
func (m *Manager) finishRestart(name string, e *entry) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	e.restart = nil
	current, ok := m.entries[name]
	var err error
	switch {
	case m.closed:
		err = errManagerClosed
	case !ok:
		err = fmt.Errorf("%w: %q was removed while its restart waited for running calls", ErrServiceNotFound, name)
	case current != e && current.inst == nil:
		err = fmt.Errorf("restart service %q: replaced by a reload: %s", name, current.status.Reason)
	}
	m.mu.Unlock()
	if err != nil || current != e {
		return err
	}

	spec := e.spec
	now := time.Now().UTC()
	refs := m.currentPublicationRefs()
	base := baseStatus(m.rt.Config(), m.rt.PublicationConfig(), refs, spec, now)
	stateRoot, err := ensureStateRoot(m.rt.CityPath(), spec)
	base.StateRoot = stateRoot
	if err != nil {
		base.State = "degraded"
		base.LocalState = "config_error"
		base.Reason = err.Error()
		m.mu.Lock()
		e.inst = nil
		e.status = base
		m.mu.Unlock()
		return fmt.Errorf("restart service %q: %w", name, err)
	}

	var newInst Instance
	switch spec.KindOrDefault() {
	case "workflow":
		if factory := lookupWorkflowContract(spec.Workflow.Contract); factory != nil {
			newInst, err = factory(m.rt, spec)
		} else {
			err = fmt.Errorf("unsupported workflow contract %q", spec.Workflow.Contract)
		}
	case "proxy_process":
		newInst, err = m.startProxyProcess(context.Background(), m.rt, spec, base)
	default:
		err = fmt.Errorf("unsupported kind %q", spec.Kind)
	}
	if err != nil {
		base.State = "degraded"
		base.LocalState = "restart_failed"
		base.Reason = err.Error()
		m.mu.Lock()
		e.inst = nil
		e.status = base
		m.mu.Unlock()
		return fmt.Errorf("restart service %q: %w", name, err)
	}

	base = mergeStatus(base, newInst.Status())
	m.mu.Lock()
	e.setInstance(newInst)
	m.publish(e, base, now)
	m.mu.Unlock()
	return nil
}

// AuthorizeAndServeHTTP routes /svc/{name}/... requests to the matching
// service instance using one registry snapshot for authorization and dispatch.
// The registry is not locked while authorize runs or while the service
// answers. The call holds only its instance's gate, which an ending waits for.
func (m *Manager) AuthorizeAndServeHTTP(name string, w http.ResponseWriter, r *http.Request, authorize func(Status) bool) bool {
	subpath, ok := serviceSubpath(r.URL.Path, name)
	if !ok {
		return false
	}
	m.mu.RLock()
	e, ok := m.entries[name]
	if !ok {
		m.mu.RUnlock()
		return false
	}
	status, inst, calls := e.status, e.inst, e.calls
	routable := !m.closed && inst != nil
	var call *gatedCall
	if routable {
		call = calls.enter()
	}
	m.mu.RUnlock()
	if call != nil {
		defer call.leave()
	}

	if authorize != nil && !authorize(status) {
		return true
	}
	if !routable {
		return false
	}
	if call == nil {
		// Only a Restart ends an instance that the registry still routes to.
		refuseUnforwarded(w, "service_restarting")
		return true
	}
	if calls.cut.Err() != nil {
		// The authorization outlasted an ending's wait.
		refuseUnforwarded(w, "service_closed")
		return true
	}
	r, release := call.bind(r)
	defer release()
	return inst.HandleHTTP(w, r, subpath)
}

// refuseUnforwarded answers a call that reached no instance and never will.
func refuseUnforwarded(w http.ResponseWriter, reason string) {
	w.Header().Set(proxyNotForwardedHeader, "true")
	http.Error(w, serviceUnavailableMessage(reason), http.StatusServiceUnavailable)
}

// ServeHTTP routes /svc/{name}/... requests to the matching service instance.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) bool {
	path := strings.TrimPrefix(r.URL.Path, "/svc/")
	if path == r.URL.Path || path == "" {
		return false
	}
	name := path
	if i := strings.IndexByte(path, '/'); i >= 0 {
		name = path[:i]
	}
	return m.AuthorizeAndServeHTTP(name, w, r, nil)
}

func serviceSubpath(path, name string) (string, bool) {
	mountPath := "/svc/" + name
	switch {
	case name == "":
		return "", false
	case path == mountPath:
		return "/", true
	case strings.HasPrefix(path, mountPath+"/"):
		return path[len(mountPath):], true
	default:
		return "", false
	}
}

func baseStatus(cfg *config.City, pubCfg supervisor.PublicationConfig, refs publicationRefs, svc config.Service, now time.Time) Status {
	visibility := svc.PublicationVisibilityOrDefault()
	status := Status{
		ServiceName:      svc.Name,
		Kind:             svc.KindOrDefault(),
		WorkflowContract: svc.Workflow.Contract,
		MountPath:        svc.MountPathOrDefault(),
		PublishMode:      svc.PublishModeOrDefault(),
		Visibility:       visibility,
		Hostname:         svc.PublicationHostnameOrDefault(),
		StateRoot:        svc.StateRootOrDefault(),
		State:            "ready",
		LocalState:       "ready",
		PublicationState: "private",
		UpdatedAt:        now,
		AllowWebSockets:  svc.Publication.AllowWebSockets,
	}

	switch visibility {
	case "private":
		status.PublicationState = "private"
	default:
		publishedURL, publicationReason := derivePublishedURL(pubCfg, refs, svc)
		if publishedURL != "" {
			status.URL = publishedURL
			status.PublicationState = "published"
			status.Reason = publicationReason
			break
		}
		if status.PublishMode == "direct" {
			if baseURL := directBaseURL(cfg); baseURL != "" {
				status.URL = strings.TrimRight(baseURL, "/") + status.MountPath
				status.PublicationState = "direct"
				status.Reason = "route_active"
				break
			}
			status.PublicationState = "blocked"
			status.Reason = "direct_base_url_unavailable"
			break
		}
		status.PublicationState = "blocked"
		if publicationReason != "" {
			status.Reason = publicationReason
		} else {
			status.Reason = "publication_unavailable"
		}
	}

	return status
}

func loadPublicationRefs(path, cityPath string) publicationRefs {
	refs, exists, err := supervisor.LoadCityPublicationRefs(path, cityPath)
	return publicationRefs{
		refs:   refs,
		exists: exists,
		err:    err,
	}
}

func mergeStatus(base, override Status) Status {
	if override.ServiceName != "" {
		base.ServiceName = override.ServiceName
	}
	if override.Kind != "" {
		base.Kind = override.Kind
	}
	if override.WorkflowContract != "" {
		base.WorkflowContract = override.WorkflowContract
	}
	if override.MountPath != "" {
		base.MountPath = override.MountPath
	}
	if override.PublishMode != "" {
		base.PublishMode = override.PublishMode
	}
	if override.Visibility != "" {
		base.Visibility = override.Visibility
	}
	if override.Hostname != "" {
		base.Hostname = override.Hostname
	}
	if override.StateRoot != "" {
		base.StateRoot = override.StateRoot
	}
	if override.URL != "" {
		base.URL = override.URL
	}
	if override.State != "" {
		base.State = override.State
	}
	if override.LocalState != "" {
		base.LocalState = override.LocalState
	}
	if override.PublicationState != "" {
		base.PublicationState = override.PublicationState
	}
	if override.Reason != "" {
		base.Reason = override.Reason
	}
	base.AllowWebSockets = base.AllowWebSockets || override.AllowWebSockets
	if !override.UpdatedAt.IsZero() {
		base.UpdatedAt = override.UpdatedAt
	}
	return base
}

func ensureStateRoot(cityPath string, svc config.Service) (string, error) {
	root := svc.StateRootOrDefault()
	absRoot := root
	if !filepath.IsAbs(absRoot) {
		absRoot = filepath.Join(cityPath, absRoot)
	}
	for _, dir := range []struct {
		path string
		mode os.FileMode
	}{
		{absRoot, 0o750},
		{filepath.Join(absRoot, "data"), 0o750},
		{filepath.Join(absRoot, "run"), 0o750},
		{filepath.Join(absRoot, "logs"), 0o750},
		{filepath.Join(absRoot, "secrets"), 0o700},
	} {
		if err := os.MkdirAll(dir.path, dir.mode); err != nil {
			return root, err
		}
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return root, err
		}
	}
	return root, nil
}

func directBaseURL(cfg *config.City) string {
	if cfg == nil || cfg.API.Port <= 0 || !cfg.API.LegacyTCPListenerEnabled() {
		return ""
	}
	bind := cfg.API.BindOrDefault()
	switch bind {
	case "", "0.0.0.0", "::", "[::]":
		return ""
	}
	return "http://" + net.JoinHostPort(bind, strconv.Itoa(cfg.API.Port))
}

func (m *Manager) syncPublishedServiceMetadata() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return writePublishedServiceMetadata(m.rt.CityPath(), statusMapFromEntries(m.entries))
}

func (m *Manager) logPublicationRefsError(refs publicationRefs) {
	if refs.err == nil {
		m.lastPublicationError = ""
		return
	}
	msg := refs.err.Error()
	if msg == m.lastPublicationError {
		return
	}
	m.lastPublicationError = msg
	m.log.Printf("workspacesvc: load publication refs for %s from %s: %v", m.rt.CityPath(), m.rt.PublicationStorePath(), refs.err)
}

func (m *Manager) currentPublicationRefs() publicationRefs {
	refs := loadPublicationRefs(m.rt.PublicationStorePath(), m.rt.CityPath())
	m.logPublicationRefsError(refs)
	if refs.err == nil && refs.exists {
		m.lastPublicationRefs = refs
		m.havePublicationCache = true
		return refs
	}
	if m.havePublicationCache {
		return m.lastPublicationRefs
	}
	return refs
}

func statusMapFromEntries(entries map[string]*entry) map[string]Status {
	statuses := make(map[string]Status, len(entries))
	for name, e := range entries {
		statuses[name] = e.status
	}
	return statuses
}

func statusMapFromPlans(plans []servicePlan) map[string]Status {
	statuses := make(map[string]Status, len(plans))
	for _, plan := range plans {
		statuses[plan.spec.Name] = plan.base
	}
	return statuses
}

func proxyProcessPublicationContextChanged(current, next Status) bool {
	return current.Kind == "proxy_process" &&
		(current.URL != next.URL ||
			current.Visibility != next.Visibility ||
			current.PublicationState != next.PublicationState)
}

func writePublishedServiceMetadata(cityPath string, statuses map[string]Status) error {
	dir := citylayout.PublishedServicesDir(cityPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create published services dir: %w", err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		return fmt.Errorf("chmod published services dir: %w", err)
	}

	current := make(map[string]struct{}, len(statuses))
	for name, status := range statuses {
		current[name] = struct{}{}
		path := filepath.Join(dir, name+".json")
		snapshot := publishedServiceSnapshot{
			ServiceName: name,
			Published:   status.URL != "",
			Visibility:  status.Visibility,
			CurrentURL:  status.URL,
			URLVersion:  loadPublishedServiceURLVersion(path, status.URL),
		}
		if err := writeJSONAtomically(path, snapshot, 0o640); err != nil {
			return fmt.Errorf("write published service metadata for %q: %w", name, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read published services dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.Contains(entry.Name(), ".json.tmp.") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove stale published service temp file %q: %w", entry.Name(), err)
			}
			continue
		}
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if _, ok := current[name]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale published service metadata %q: %w", entry.Name(), err)
		}
	}
	return nil
}

func loadPublishedServiceURLVersion(path, url string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		if url == "" {
			return 0
		}
		return 1
	}
	var snapshot publishedServiceSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		if url == "" {
			return 0
		}
		return 1
	}
	if url == "" {
		if snapshot.URLVersion > 0 {
			return snapshot.URLVersion
		}
		return 0
	}
	if snapshot.CurrentURL == url {
		if snapshot.URLVersion > 0 {
			return snapshot.URLVersion
		}
		return 1
	}
	if snapshot.URLVersion > 0 {
		return snapshot.URLVersion + 1
	}
	return 1
}

func writeJSONAtomically(path string, payload any, mode os.FileMode) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}
