package workspacesvc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/cacheexec"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/execenv"
)

const (
	proxyProcessReadyTimeout   = 5 * time.Second
	proxyProcessRestartBackoff = 1 * time.Second
	proxyProcessShutdownWait   = 2 * time.Second
	proxyErrorLogInterval      = time.Minute
	proxyNotForwardedHeader    = "X-GC-Proxy-Not-Forwarded"
)

// Advisory service-health contract: a 2xx health_path response may carry
// X-GC-Health: degraded (plus X-GC-Health-Reason) to report a partial
// failure — e.g. a Slack adapter whose inbound event stream is dead while
// outbound still works (gp-rol). The supervisor then shows State=degraded
// with the reason but keeps LocalState=ready, so traffic keeps flowing;
// only a non-2xx (or unreachable) health check gates routing. Services
// that never set the header behave exactly as before.
const (
	serviceHealthHeader       = "X-GC-Health"
	serviceHealthReasonHeader = "X-GC-Health-Reason"
	serviceHealthDegraded     = "degraded"
)

var errProxyProcessExitedEarly = errors.New("process exited before listener became ready")

// extraHelperEnv is an env-list builder that proxy_process tests can augment
// to inject additional KEY=VALUE entries into the helper subprocess
// environment (e.g. GC_TESTENV_PASSTHROUGH for internal/testenv). Production
// leaves it nil. Tests are serial so no locking is needed.
var extraHelperEnv []string

type proxyProcessInstance struct {
	rt           RuntimeContext
	log          *log.Logger
	svc          config.Service
	publication  Status
	absStateRoot string
	socketPath   string
	healthPath   string
	transport    *http.Transport

	mu          sync.Mutex
	cmd         *exec.Cmd
	doneCh      chan struct{}
	nextRestart time.Time
	closed      bool
	status      Status
	// quietUntil is when the next failure to reach the process goes in the log.
	quietUntil time.Time
}

func newProxyProcessInstance(ctx context.Context, rt RuntimeContext, svc config.Service, publication Status) (Instance, error) {
	absRoot := svc.StateRootOrDefault()
	if !filepath.IsAbs(absRoot) {
		absRoot = filepath.Join(rt.CityPath(), absRoot)
	}
	socketPath, err := allocateProxyProcessSocketPath(rt.CityPath(), svc.Name)
	if err != nil {
		return nil, err
	}
	inst := &proxyProcessInstance{
		rt:           rt,
		log:          newServiceLog(rt),
		svc:          svc,
		publication:  publication,
		absStateRoot: absRoot,
		socketPath:   socketPath,
		healthPath:   svc.Process.HealthPath,
		transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
		status: Status{
			ServiceName: svc.Name,
			Kind:        svc.KindOrDefault(),
			State:       "starting",
			LocalState:  "starting",
			UpdatedAt:   time.Now().UTC(),
		},
	}
	if err := inst.start(ctx, time.Now().UTC()); err != nil {
		if cleanupErr := cleanupProxyProcessSocketPath(socketPath); cleanupErr != nil {
			return nil, fmt.Errorf("%w; %w", err, cleanupErr)
		}
		return nil, err
	}
	return inst, nil
}

func (p *proxyProcessInstance) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.status
	out.UpdatedAt = time.Now().UTC()
	return out
}

// HandleHTTP forwards the call to the process. Whoever may call the service may
// not know this host, and a failure can name its paths. So the caller of a
// service that does not answer hears only that, or one of gc's own words. The
// failure itself is in the service's status or in the log.
func (p *proxyProcessInstance) HandleHTTP(w http.ResponseWriter, r *http.Request, subpath string) bool {
	p.mu.Lock()
	closed := p.closed
	ready := !closed && p.cmd != nil && p.status.LocalState == "ready"
	transport := p.transport
	p.mu.Unlock()

	if !ready {
		reason := ""
		if closed {
			reason = "service_closed"
		}
		refuseUnforwarded(w, reason)
		return true
	}

	target := &url.URL{Scheme: "http", Host: "gc-service"}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		ModifyResponse: func(resp *http.Response) error {
			// Only this proxy can attest that a request was never forwarded.
			resp.Header.Del(proxyNotForwardedHeader)
			if resp.StatusCode == http.StatusSwitchingProtocols {
				connectionUpgraded(r.Context())
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var op *net.OpError
			if errors.As(err, &op) && op.Op == "dial" {
				w.Header().Set(proxyNotForwardedHeader, "true")
			}
			reason := ""
			if errors.Is(err, errServiceEnded) {
				reason = errServiceEnded.Error()
			} else {
				p.logProxyError(err)
			}
			http.Error(w, serviceUnavailableMessage(reason), http.StatusBadGateway)
		},
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.URL.Path = subpath
			req.Out.URL.RawPath = subpath
			req.Out.Host = ""
		},
	}
	proxy.ServeHTTP(w, r)
	return true
}

// logProxyError puts a failure to reach the process in the log, at most one in
// each proxyErrorLogInterval: callers can cause as many as they like. A caller
// that went away is no failure of the service.
func (p *proxyProcessInstance) logProxyError(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	now := time.Now()
	p.mu.Lock()
	quiet := now.Before(p.quietUntil)
	if !quiet {
		p.quietUntil = now.Add(proxyErrorLogInterval)
	}
	p.mu.Unlock()
	if !quiet {
		p.log.Printf("workspacesvc: service %s did not answer a call: %v", p.svc.Name, err)
	}
}

func (p *proxyProcessInstance) Tick(ctx context.Context, now time.Time) {
	p.mu.Lock()
	closed := p.closed
	shouldStart := p.cmd == nil && (p.nextRestart.IsZero() || !now.Before(p.nextRestart))
	p.mu.Unlock()
	if closed {
		return
	}
	if shouldStart {
		if err := p.start(ctx, now); err != nil {
			p.mu.Lock()
			p.status.State = "degraded"
			p.status.LocalState = "degraded"
			p.status.Reason = err.Error()
			p.status.UpdatedAt = now
			p.nextRestart = now.Add(proxyProcessRestartBackoff)
			p.mu.Unlock()
		}
		return
	}
	if err := p.checkHealth(now); err != nil {
		p.mu.Lock()
		if !p.closed && p.cmd != nil {
			p.status.State = "degraded"
			p.status.LocalState = "degraded"
			p.status.Reason = err.Error()
			p.status.UpdatedAt = now
		}
		p.mu.Unlock()
	}
}

func (p *proxyProcessInstance) Close() error {
	p.mu.Lock()
	p.closed = true
	cmd := p.cmd
	p.cmd = nil
	p.status.State = "stopped"
	p.status.LocalState = "stopped"
	p.status.Reason = "service_closed"
	p.status.UpdatedAt = time.Now().UTC()
	p.mu.Unlock()

	removeErr := cleanupProxyProcessSocketPath(p.socketPath)
	if cmd != nil {
		if err := stopProcessGroup(cmd); err != nil {
			if removeErr != nil {
				return fmt.Errorf("%w; %w", err, removeErr)
			}
			return err
		}
	}
	return removeErr
}

func (p *proxyProcessInstance) start(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithDeadline(ctx, now.Add(proxyProcessReadyTimeout))
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Survivors of a previous supervisor hard exit keep running re-parented
	// to init; spawning next to them accumulates duplicates (ga-mukg0s).
	// Best-effort sweep before every spawn, scoped to this instance's state
	// root so sibling cities' orphans are untouched; see orphan_reap.go.
	reapOrphanedServiceProcesses(p.log, newOrphanIdentity(p.svc.Name, p.absStateRoot, p.svc.Process.Command))

	// The directory may be gone since the last start: it lies under the temp
	// root, and more than this process may remove it.
	if err := holdSocketDir(p.socketPath); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(p.absStateRoot, "logs", "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("open service log: %w", err)
	}
	_ = os.Remove(p.socketPath)

	cmd := exec.Command(p.svc.Process.Command[0], p.svc.Process.Command[1:]...)
	cmd.Dir = p.commandDir()
	cmd.Env = append(os.Environ(), citylayout.CityRuntimeEnvForRuntimeDir(p.rt.CityPath(), citylayout.TrustedAmbientCityRuntimeDir(p.rt.CityPath()))...)
	cmd.Env = append(cmd.Env,
		"GC_SERVICE_NAME="+p.svc.Name,
		"GC_SERVICE_STATE_ROOT="+p.absStateRoot,
		// Scaffolded at 0700 by ensureStateRoot; the sanctioned home for
		// pack-managed credentials (bot tokens etc.).
		"GC_SERVICE_SECRETS_DIR="+filepath.Join(p.absStateRoot, "secrets"),
		"GC_SERVICE_RUN_ROOT="+filepath.Join(p.absStateRoot, "run"),
		"GC_SERVICE_SOCKET="+p.socketPath,
		"GC_SERVICE_URL_PREFIX="+citylayout.PublicServiceMountPath(p.rt.CityName(), p.svc.Name),
		"GC_SERVICE_PUBLIC_URL="+p.publication.URL,
		"GC_SERVICE_VISIBILITY="+p.publication.Visibility,
		"GC_PUBLISHED_SERVICES_DIR="+citylayout.PublishedServicesDir(p.rt.CityPath()),
	)
	cmd.Env = append(cmd.Env, extraHelperEnv...)
	cmd.Env = execenv.WithUsageMetricsDisabled(cmd.Env)
	cacheexec.GuardCachedExecCommand(cacheexec.WithCity(ctx, p.rt.CityPath()), cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = proxyProcessSysProcAttr()
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("start process: %w", err)
	}

	p.mu.Lock()
	p.cmd = cmd
	doneCh := make(chan struct{})
	p.doneCh = doneCh
	p.nextRestart = time.Time{}
	p.status.State = "starting"
	p.status.LocalState = "starting"
	p.status.Reason = ""
	p.status.UpdatedAt = now
	p.mu.Unlock()

	go func(cmd *exec.Cmd, logFile *os.File, doneCh chan struct{}) {
		err := cmd.Wait()
		_ = logFile.Close()

		p.mu.Lock()
		defer close(doneCh)
		defer p.mu.Unlock()
		if p.cmd != cmd {
			return
		}
		p.cmd = nil
		if p.closed {
			return
		}
		p.status.State = "degraded"
		p.status.LocalState = "degraded"
		p.status.Reason = processExitReason(err)
		p.status.UpdatedAt = time.Now().UTC()
		p.nextRestart = time.Now().UTC().Add(proxyProcessRestartBackoff)
	}(cmd, logFile, doneCh)

	if err := p.waitReady(now.Add(proxyProcessReadyTimeout)); err != nil {
		if !errors.Is(err, errProxyProcessExitedEarly) {
			_ = stopProcessGroup(cmd)
		}
		dir := filepath.Dir(p.socketPath)
		if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("socket directory %s is missing: %w", dir, err)
		}
		return err
	}

	p.mu.Lock()
	// checkHealth (via waitReady) may already have recorded an advisory
	// degraded state; only promote when nothing observed a health verdict.
	if p.cmd == cmd && !p.closed && p.status.State == "starting" {
		p.status.State = "ready"
		p.status.LocalState = "ready"
		p.status.Reason = ""
		p.status.UpdatedAt = time.Now().UTC()
	}
	p.mu.Unlock()
	return nil
}

func (p *proxyProcessInstance) waitReady(deadline time.Time) error {
	for time.Now().Before(deadline) {
		p.mu.Lock()
		closed := p.closed
		doneCh := p.doneCh
		p.mu.Unlock()
		if closed {
			return errors.New("service closed")
		}
		select {
		case <-doneCh:
			return errProxyProcessExitedEarly
		default:
		}
		if conn, err := net.DialTimeout("unix", p.socketPath, 100*time.Millisecond); err == nil {
			_ = conn.Close()
			if p.healthPath == "" {
				return nil
			}
			if err := p.checkHealth(time.Now().UTC()); err == nil {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("service %q did not become ready before timeout", p.svc.Name)
}

func (p *proxyProcessInstance) checkHealth(now time.Time) error {
	if p.healthPath == "" {
		p.mu.Lock()
		if p.cmd != nil && !p.closed {
			p.status.State = "ready"
			p.status.LocalState = "ready"
			p.status.Reason = ""
			p.status.UpdatedAt = now
		}
		p.mu.Unlock()
		return nil
	}

	client := &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: p.transport,
	}
	req, err := http.NewRequest(http.MethodGet, "http://gc-service"+p.healthPath, nil)
	if err != nil {
		return fmt.Errorf("build health request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health check returned %d", resp.StatusCode)
	}

	state, reason := "ready", ""
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get(serviceHealthHeader)), serviceHealthDegraded) {
		state = serviceHealthDegraded
		reason = strings.TrimSpace(resp.Header.Get(serviceHealthReasonHeader))
		if reason == "" {
			reason = "service reported degraded"
		}
	}

	p.mu.Lock()
	if p.cmd != nil && !p.closed {
		p.status.State = state
		// A 2xx means the service is serving: advisory degradation must
		// not gate the proxy (HandleHTTP routes on LocalState).
		p.status.LocalState = "ready"
		p.status.Reason = reason
		p.status.UpdatedAt = now
	}
	p.mu.Unlock()
	return nil
}

func (p *proxyProcessInstance) commandDir() string {
	if p.svc.SourceDir != "" {
		return p.svc.SourceDir
	}
	return p.rt.CityPath()
}

// socketHoldSuffix names the file that holds a socket's directory. The sockets
// of one city share a directory, and every process that serves the city removes
// it when it is empty. A child that has not bound its socket yet has no other
// file there.
const socketHoldSuffix = ".hold"

// socketDirTries bounds how often a socket's directory is made again when
// another process removes it before the hold is in it.
const socketDirTries = 3

// allocateProxyProcessSocketPath returns a socket path that no other service
// uses, with its hold in place.
func allocateProxyProcessSocketPath(cityPath, serviceName string) (string, error) {
	sum := sha256.Sum256([]byte(cityPath))
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("gcsvc-%d", os.Getuid()), hex.EncodeToString(sum[:4]))
	prefix := config.NormalizePublicationLabel(serviceName, "svc")
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	var hold string
	err := inSocketDir(dir, func() error {
		file, err := os.CreateTemp(dir, prefix+"-*.sock"+socketHoldSuffix)
		if err != nil {
			return err
		}
		hold = file.Name()
		return file.Close()
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(hold, socketHoldSuffix), nil
}

// holdSocketDir makes the socket's directory again if it is gone, and puts the
// socket's hold back into it.
func holdSocketDir(socketPath string) error {
	return inSocketDir(filepath.Dir(socketPath), func() error {
		file, err := os.OpenFile(socketPath+socketHoldSuffix, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		return file.Close()
	})
}

// inSocketDir makes the directory, for its owner only, and runs hold, which
// creates a file in it.
func inSocketDir(dir string, hold func() error) error {
	var err error
	for range socketDirTries {
		if err = os.MkdirAll(dir, 0o750); err == nil {
			err = os.Chmod(dir, 0o700)
		}
		if err == nil {
			err = hold()
		}
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("make socket directory %s: %w", dir, err)
	}
	return nil
}

// cleanupProxyProcessSocketPath removes the socket and its hold, and their
// directory with the last hold in it.
func cleanupProxyProcessSocketPath(path string) error {
	for _, file := range []string{path, path + socketHoldSuffix} {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove socket path: %w", err)
		}
	}
	dir := filepath.Dir(path)
	root := filepath.Join(os.TempDir(), fmt.Sprintf("gcsvc-%d", os.Getuid()))
	if filepath.Dir(dir) != root {
		return nil
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) {
		return fmt.Errorf("remove socket dir: %w", err)
	}
	if err := os.Remove(root); err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) {
		return fmt.Errorf("remove socket root dir: %w", err)
	}
	return nil
}

func processExitReason(err error) string {
	if err == nil {
		return "process_exited"
	}
	return fmt.Sprintf("process exited: %v", err)
}

func serviceUnavailableMessage(reason string) string {
	if reason == "" {
		return "service unavailable"
	}
	return "service unavailable: " + reason
}

func stopProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	deadline := time.Now().Add(proxyProcessShutdownWait)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-cmd.Process.Pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	return nil
}
