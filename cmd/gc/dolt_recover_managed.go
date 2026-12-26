package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/go-sql-driver/mysql"
)

type managedDoltRecoverReport struct {
	DiagnosedReadOnly bool
	HadPID            bool
	Forced            bool
	Ready             bool
	PID               int
	Port              int
	Healthy           bool
	Restarted         bool
	Busy              bool
}

type managedDoltRecoveryOps struct {
	queryProbe       func(host, port, user string) error
	healthCheck      func(host, port, user string) (managedDoltSQLHealthReport, error)
	stop             func(cityPath, port string) (managedDoltStopReport, error)
	preflightCleanup func(cityPath string) error
	start            func(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltStartReport, error)
	publish          func(cityPath string) error
	failedCleanup    func(cityPath string, pid, port int, cause error) error
	serverOwned      func(pid int, layout managedDoltRuntimeLayout) (bool, error)
}

func defaultManagedDoltRecoveryOps() managedDoltRecoveryOps {
	probes := managedDoltOwnProbes()
	return managedDoltRecoveryOps{
		queryProbe: probes.query,
		healthCheck: func(host, port, user string) (managedDoltSQLHealthReport, error) {
			return probes.healthCheck(host, port, user, true, false)
		},
		stop: func(cityPath, port string) (managedDoltStopReport, error) {
			return stopManagedDoltProcessWithOptions(cityPath, port, false)
		},
		preflightCleanup: managedDoltPreflightCleanupFn,
		start: func(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltStartReport, error) {
			return startManagedDoltProcessWithOptions(cityPath, host, port, user, logLevel, -1, timeout, false)
		},
		publish:       publishManagedDoltRuntimeStateIfOwned,
		failedCleanup: cleanupFailedManagedDoltRecovery,
		serverOwned:   recordedPIDIsManagedDolt,
	}
}

// recordedPIDIsManagedDolt asks of a recorded pid what the stop path asks of
// its target. The stop path may read a process it cannot inspect as somebody
// else's, because that leaves the process alone. Here the same reading would
// restart a live server on a machine too loaded to answer ps, so it is an error.
func recordedPIDIsManagedDolt(pid int, layout managedDoltRuntimeLayout) (bool, error) {
	owned, _, err := inspectManagedDoltOwnershipWithError(pid, layout)
	if err != nil && pidAlive(pid) {
		return false, fmt.Errorf("inspecting pid %d: %w", pid, err)
	}
	return owned, nil
}

func recoverManagedDoltProcess(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltRecoverReport, error) {
	return recoverManagedDoltProcessWithOps(cityPath, host, port, user, logLevel, timeout, defaultManagedDoltRecoveryOps())
}

func recoverManagedDoltProcessWithOps(cityPath, host, port, user, logLevel string, timeout time.Duration, ops managedDoltRecoveryOps) (managedDoltRecoverReport, error) {
	if strings.TrimSpace(cityPath) == "" {
		return managedDoltRecoverReport{}, fmt.Errorf("missing city path")
	}
	if strings.TrimSpace(port) == "" {
		return managedDoltRecoverReport{}, fmt.Errorf("missing port")
	}
	host = normalizeManagedDoltBindHost(host)
	if strings.TrimSpace(user) == "" {
		user = "root"
	}
	if strings.TrimSpace(logLevel) == "" {
		logLevel = "warning"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Refuse before opening or waiting on the legacy lock: that wait probes a
	// listener and can publish state while a provider-owned scope is pending.
	if err := admitLegacyManagedDoltLifecycle(cityPath); err != nil {
		return managedDoltRecoverReport{}, err
	}

	report := managedDoltRecoverReport{}
	lockFile, layout, err := openManagedDoltLifecycleLock(cityPath)
	if err != nil {
		return report, err
	}
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
	}()
	locked, err := tryManagedDoltLifecycleLock(lockFile)
	if err != nil {
		return report, err
	}
	if !locked {
		observed, acquired, waitErr := waitForManagedDoltLifecycleOrReady(ctx, cityPath, host, port, user, lockFile, &report)
		if waitErr != nil {
			return report, waitErr
		}
		if observed {
			if err := admitLegacyManagedDoltLifecycle(cityPath); err != nil {
				return report, err
			}
			clearManagedDoltBusyIfIdle(layout)
			if err := ops.publish(cityPath); err != nil {
				return report, fmt.Errorf("publish managed dolt runtime state: %w", err)
			}
			lockFile = nil
			return report, nil
		}
		locked = acquired
	}
	if !locked {
		return report, fmt.Errorf("managed dolt lifecycle lock not acquired")
	}
	defer releaseManagedDoltLifecycleLock(lockFile)
	lockFile = nil
	if err := admitLegacyManagedDoltLifecycle(cityPath); err != nil {
		return report, err
	}

	if parsedPort, parseErr := strconv.Atoi(strings.TrimSpace(port)); parseErr == nil {
		report.Port = parsedPort
	}

	if recoverManagedDoltObservedRebindPossible(cityPath, port) {
		observePort := port
		if alternatePort := recoverManagedDoltObservedPort(cityPath, port); alternatePort != "" {
			observePort = alternatePort
		}
		if ready := observeExistingManagedDoltForRecovery(ctx, cityPath, host, observePort, user, recoverManagedDoltExistingObserveTimeout(timeout), &report); ready && recoverManagedDoltShouldReuseExisting(report.Port, port) {
			report.Ready = true
			report.Healthy = true
			clearManagedDoltBusy(layout)
			if err := ops.publish(cityPath); err != nil {
				return report, fmt.Errorf("publish managed dolt runtime state: %w", err)
			}
			return report, nil
		}
	}

	// A server that answers the query is alive, however long its health check
	// takes: that check also writes, and can wait behind another writer.
	probe := func(ctx context.Context, port string) (answered bool, health managedDoltSQLHealthReport, err error) {
		if _, err := boundedRecoveryProbe(ctx, func() (struct{}, error) {
			return struct{}{}, ops.queryProbe(host, port, user)
		}); err != nil {
			return false, managedDoltSQLHealthReport{}, err
		}
		health, err = boundedRecoveryProbe(ctx, func() (managedDoltSQLHealthReport, error) {
			return ops.healthCheck(host, port, user)
		})
		return true, health, err
	}
	answered, health, probeErr := probe(ctx, port)
	healthy := func() bool { return probeErr == nil && health.QueryReady && health.ReadOnly == "false" }
	readOnly := func() bool { return probeErr == nil && health.ReadOnly == "true" }
	var recorded doltRuntimeState
	if !healthy() {
		// A client that could not dial when it chose a port asks for a free
		// one, or for a stranger's. No bad answer from there counts against
		// the recorded server.
		recorded, err = recordedManagedDolt(ctx, cityPath, port, layout, ops.serverOwned)
		if err != nil {
			releaseProviderRecover(layout)
			return report, fmt.Errorf("managed dolt not judged, this client cannot read its runtime state: %w", err)
		}
		if recordedPort := strconv.Itoa(recorded.Port); recorded.PID > 0 && recordedPort != port {
			port, report.Port = recordedPort, recorded.Port
			answered, health, probeErr = probe(ctx, port)
		}
	}
	// A living, recorded server is stopped at once only on proof of its own
	// fault: it says that it is read-only, or its port refuses. Any other error
	// is unproven, but for an error of this client's, and gets the busy minute,
	// or the write limit when the server answered the query and is at work.
	unproven := func() bool { return !healthy() && !readOnly() && !managedDoltClientFault(probeErr) }
	// At its connection limit the server lets a connection wait as long as the
	// query may take, then closes it. Which comes first is chance, so a query
	// that ends that way is a miss like one that timed out.
	atWork := func() bool {
		return recoveryProbeTimedOut(probeErr) || recoveryProbeTurnedAway(probeErr)
	}
	deferrable := recorded.PID > 0 && unproven() && !managedDoltPortRefuses(ctx, host, port)
	// Once the recovery's own time is over, only a healthy or a read-only answer
	// still counts. Any other may be cut off by that end, not slow, and neither
	// starts the busy minute nor ends it. That end can come at any moment, so
	// one look at the time judges both alive and busy.
	judge := func() (alive, busy bool) {
		outOfTime := ctx.Err() != nil && !healthy() && !readOnly()
		alive = answered && !outOfTime && (!unproven() || atWork())
		busy = deferrable && !outOfTime && unproven()
		return alive, busy
	}
	alive, busy := judge()
	// expired goes by what judge said, and does not look at the time again.
	expired := func() bool {
		if alive {
			clearManagedDoltBusy(layout)
			return managedDoltStreakExpired(managedDoltUnwrittenPath(layout), managedDoltUnwrittenLimit)
		}
		return managedDoltStreakExpired(managedDoltBusyPath(layout), managedDoltBusyLimit)
	}
	if busy && expired() {
		// Nothing records the answers a server gives between two recovers,
		// so the streak can be older than all of them. Ask once more. A server
		// whose write check failed, not one that was slow, can be too slow to
		// fail it twice in one recovery, so this probe then ends while the
		// recovery can still decide. After any other answer it has all the time.
		// So past the write limit only the recovery's own end can cut it off, and
		// that decides nothing: a server that is alive is not stopped on one miss.
		lastCtx := ctx
		writeCheckFailed := !alive && probeErr != nil && health.QueryReady
		if deadline, ok := ctx.Deadline(); ok && writeCheckFailed {
			var cancelLast context.CancelFunc
			lastCtx, cancelLast = context.WithDeadline(ctx, deadline.Add(-managedDoltDecisionReserve))
			defer cancelLast()
		}
		lastAnswered, lastHealth, lastErr := probe(lastCtx, port)
		// A probe that was cut off says nothing, and the first answer stands. A
		// whole answer counts, also when the time ends just after it.
		if cutOff := lastCtx.Err() != nil && recoveryProbeTimedOut(lastErr); !cutOff {
			answered, health, probeErr = lastAnswered, lastHealth, lastErr
		}
		alive, busy = judge()
		busy = busy && !expired()
	}
	if alive {
		clearManagedDoltBusy(layout)
	}
	switch {
	case readOnly():
		report.DiagnosedReadOnly = true
	case healthy():
		report.Ready = true
		report.Healthy = true
		clearManagedDoltUnwritten(layout)
		if err := recoverManagedDoltRepairRuntimeStateForHealthyPort(cityPath, port); err != nil {
			return report, err
		}
		if err := ops.publish(cityPath); err != nil {
			return report, fmt.Errorf("publish managed dolt runtime state: %w", err)
		}
		recoverManagedDoltPopulateReportFromRuntimeState(cityPath, port, &report)
		return report, nil
	case managedDoltClientFault(probeErr):
		// Not even a dead server is replaced: this client could not tell
		// whether the new one works, and would take it down again.
		releaseProviderRecover(layout)
		return report, fmt.Errorf("managed dolt not judged, this client cannot ask it: %w", probeErr)
	case busy:
		if probeErr == nil {
			probeErr = fmt.Errorf("health check inconclusive: query ready %t, read-only %q", health.QueryReady, health.ReadOnly)
		}
		report.Busy, report.HadPID, report.PID = true, true, recorded.PID
		return report, fmt.Errorf("managed dolt busy, deferring recovery: %w", probeErr)
	}
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("managed dolt recovery decision: %w", err)
	}

	stopReport, stopErr := ops.stop(cityPath, port)
	report.HadPID = stopReport.HadPID
	report.Forced = stopReport.Forced
	if stopReport.PID > 0 {
		report.PID = stopReport.PID
	}
	// Match shell recover semantics: stop is best-effort before restart. The
	// restart then fails on the lock the server still holds, so the reason the
	// server was not ended is kept in its log.
	if stopErr != nil {
		appendManagedDoltLog(layout.LogFile, fmt.Sprintf("stop before recovery: %v", stopErr))
	}

	if err := ops.preflightCleanup(cityPath); err != nil {
		return report, ops.failedCleanup(cityPath, report.PID, report.Port, err)
	}

	startReport, err := ops.start(cityPath, host, port, user, logLevel, timeout)
	report.Restarted = true
	report.Ready = startReport.Ready
	if startReport.PID > 0 {
		report.PID = startReport.PID
	}
	if startReport.Port > 0 {
		report.Port = startReport.Port
	} else if portNum, parseErr := strconv.Atoi(strings.TrimSpace(port)); parseErr == nil {
		report.Port = portNum
	}
	if err != nil {
		return report, err
	}

	health, err = ops.healthCheck(host, strconv.Itoa(report.Port), user)
	if managedDoltClientFault(err) {
		// The new server passed start's own check. A client that can ask it judges it.
		clearManagedDoltBusy(layout)
		clearManagedDoltUnwritten(layout)
		return report, fmt.Errorf("managed dolt restarted but not judged, this client cannot ask it: %w", err)
	}
	if err != nil {
		return report, ops.failedCleanup(cityPath, report.PID, report.Port, err)
	}
	// Not before this answer: a stop or a start that failed can leave the hung
	// server in place, and the next recover must not wait out another minute.
	clearManagedDoltBusy(layout)
	clearManagedDoltUnwritten(layout)
	if health.ReadOnly == "true" {
		report.Healthy = false
		return report, ops.failedCleanup(cityPath, report.PID, report.Port, fmt.Errorf("dolt server on %s:%d is still read-only after recovery", managedDoltConnectHost(host), report.Port))
	}
	report.Healthy = health.QueryReady
	if !report.Healthy {
		return report, ops.failedCleanup(cityPath, report.PID, report.Port, fmt.Errorf("dolt server on %s:%d is not query-ready after recovery", managedDoltConnectHost(host), report.Port))
	}
	if err := ops.publish(cityPath); err != nil {
		return report, ops.failedCleanup(cityPath, report.PID, report.Port, fmt.Errorf("publish managed dolt runtime state: %w", err))
	}
	return report, nil
}

func cleanupFailedManagedDoltRecovery(cityPath string, pid, port int, cause error) error {
	if cause == nil {
		return nil
	}
	cleanupErrs := make([]error, 0, 3)
	if pid > 0 {
		if err := terminateManagedDoltPID(cityPath, pid); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("cleanup failed: %w", err))
		}
	}
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		cleanupErrs = append(cleanupErrs, err)
	} else {
		portText := ""
		if port > 0 {
			portText = strconv.Itoa(port)
		}
		if err := clearManagedDoltRuntime(layout, portText); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	if err := clearManagedDoltRuntimeStateIfOwned(cityPath); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if len(cleanupErrs) == 0 {
		return cause
	}
	joined := append([]error{cause}, cleanupErrs...)
	return errors.Join(joined...)
}

// Only diagnostics run in the worker. A late result cannot stop a server or
// publish state, and the buffered send never waits for a caller that timed out.
func boundedRecoveryProbe[T any](ctx context.Context, probe func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	done := make(chan result, 1)
	go func() {
		value, err := probe()
		done <- result{value, err}
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case r := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return r.value, r.err
	}
}

func recoveryProbeTimedOut(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// recoveryProbeTurnedAway reports an error by which a working server turns
// away one connection or one statement. A refused connection is not one of
// them: nothing listens there.
func recoveryProbeTurnedAway(err error) bool {
	if errors.Is(err, mysql.ErrInvalidConn) || errors.Is(err, driver.ErrBadConn) {
		return true // closed unanswered, as Dolt does at its connection limit
	}
	var answer *mysql.MySQLError
	if !errors.As(err, &answer) {
		return false
	}
	switch answer.Number {
	case 1040, // too many connections
		1205, // lock wait timeout
		1213: // lost to another writer
		return true
	}
	return false
}

// Allow two normal health intervals for a slow server to answer.
const managedDoltBusyLimit = time.Minute

// Outlast the 30 minutes compaction gives one SQL call, the longest write gc
// makes, so that no write is cut while its own client still waits for it.
const managedDoltUnwrittenLimit = 35 * time.Minute

// managedDoltDecisionReserve is what the last probe before a stop leaves of the
// recovery's time after a failed write check. It covers the decision alone: the
// stop and the start have limits of their own.
const managedDoltDecisionReserve = 2 * time.Second

func managedDoltBusyPath(layout managedDoltRuntimeLayout) string {
	return filepath.Join(layout.PackStateDir, "busy-since")
}

// managedDoltUnwrittenPath keeps the time since when a server that answers
// queries has not completed a health check, which also writes.
func managedDoltUnwrittenPath(layout managedDoltRuntimeLayout) string {
	return filepath.Join(layout.PackStateDir, "unwritten-since")
}

// The lifecycle lock serializes the first timeout across recovery processes.
// A missing or untrustworthy timestamp must never authorize a restart.
func managedDoltStreakExpired(path string, limit time.Duration) bool {
	now := providerRecoverNow().UTC()
	if data, err := os.ReadFile(path); err == nil {
		if since, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data))); err == nil && !since.After(now) {
			return now.Sub(since) > limit
		}
	} else if !os.IsNotExist(err) {
		log.Printf("reading managed dolt streak timestamp: %v", err)
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, []byte(now.Format(time.RFC3339Nano)+"\n"), 0o600); err != nil {
		log.Printf("writing managed dolt streak timestamp: %v", err)
	}
	return false
}

func clearManagedDoltBusy(layout managedDoltRuntimeLayout) {
	if err := os.Remove(managedDoltBusyPath(layout)); err != nil && !os.IsNotExist(err) {
		log.Printf("removing managed dolt busy timestamp: %v", err)
	}
}

// An answered query is no reason to call this. Only a completed health check
// is, or a new server. It needs no lock: a write has just been completed.
func clearManagedDoltUnwritten(layout managedDoltRuntimeLayout) {
	if err := os.Remove(managedDoltUnwrittenPath(layout)); err != nil && !os.IsNotExist(err) {
		log.Printf("removing managed dolt unwritten timestamp: %v", err)
	}
}

// clearManagedDoltUnwrittenOfCaller is for the two commands by which a health
// pass writes. They are told a server, not a city: the provider's environment
// names it, and run by hand there may be none. A hand-run check of some other
// server at worst starts the city's count again.
func clearManagedDoltUnwrittenOfCaller() {
	city := os.Getenv("GC_CITY_PATH")
	if city == "" {
		return
	}
	layout, err := resolveManagedDoltRuntimeLayoutStrict(city)
	if err != nil {
		log.Printf("locating managed dolt unwritten timestamp: %v", err)
		return
	}
	clearManagedDoltUnwritten(layout)
}

// Standalone stops and successful health checks run outside the lifecycle
// lock. Do not create runtime state for a healthy city or wait on a restart.
func clearManagedDoltBusyIfIdle(layout managedDoltRuntimeLayout) {
	if _, err := os.Stat(managedDoltBusyPath(layout)); os.IsNotExist(err) {
		return
	}
	lock, err := openManagedDoltLifecycleLockAt(layout)
	if err != nil {
		log.Printf("opening managed dolt lock to clear busy timestamp: %v", err)
		return
	}
	defer releaseManagedDoltLifecycleLock(lock)
	if locked, err := tryManagedDoltLifecycleLock(lock); err != nil {
		log.Printf("locking managed dolt to clear busy timestamp: %v", err)
	} else if locked {
		clearManagedDoltBusy(layout)
	}
}

// managedDoltPresenceDialer asks whether anybody listens. Stubbable for tests.
var managedDoltPresenceDialer = net.Dialer{Timeout: 250 * time.Millisecond}

// recordedManagedDolt returns the city's own living server in its runtime
// state, one on the requested port before any other, or the zero state without
// one. An error means that this client cannot read a state file that is there.
func recordedManagedDolt(ctx context.Context, cityPath, requestedPort string, layout managedDoltRuntimeLayout, serverOwned func(int, managedDoltRuntimeLayout) (bool, error)) (doltRuntimeState, error) {
	var other doltRuntimeState
	for _, path := range []string{layout.StateFile, managedDoltStatePath(cityPath)} {
		state, err := readDoltRuntimeStateFile(path)
		if managedDoltClientFault(err) && !os.IsNotExist(err) {
			return doltRuntimeState{}, err
		}
		if err != nil || !recoverManagedDoltRuntimeStateMatchesRequest(cityPath, "", state) || !pidAlive(state.PID) {
			continue
		}
		owned, err := boundedRecoveryProbe(ctx, func() (bool, error) { return serverOwned(state.PID, layout) })
		if err != nil {
			log.Printf("taking managed dolt pid %d for the city's own: %v", state.PID, err)
		} else if !owned {
			continue
		}
		if strconv.Itoa(state.Port) == requestedPort {
			return state, nil
		}
		if other.PID == 0 {
			other = state
		}
	}
	return other, nil
}

// managedDoltPortRefuses reports whether nobody listens on the port. A dial
// that fails in any other way does not show that.
func managedDoltPortRefuses(ctx context.Context, host, port string) bool {
	conn, err := managedDoltPresenceDialer.DialContext(ctx, "tcp", net.JoinHostPort(managedDoltConnectHost(host), strings.TrimSpace(port)))
	if err == nil {
		_ = conn.Close()
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

func managedDoltRecoverFields(report managedDoltRecoverReport) []string {
	fields := []string{
		"diagnosed_read_only\t" + strconv.FormatBool(report.DiagnosedReadOnly),
		"had_pid\t" + strconv.FormatBool(report.HadPID),
		"forced\t" + strconv.FormatBool(report.Forced),
		"ready\t" + strconv.FormatBool(report.Ready),
		"pid\t" + strconv.Itoa(report.PID),
		"port\t" + strconv.Itoa(report.Port),
		"healthy\t" + strconv.FormatBool(report.Healthy),
		"restarted\t" + strconv.FormatBool(report.Restarted),
	}
	if report.Busy {
		fields = append(fields, "busy\ttrue")
	}
	return fields
}

func recoverManagedDoltExistingObserveTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 5 * time.Second
	}
	if timeout < 5*time.Second {
		return timeout
	}
	return 5 * time.Second
}

func recoverManagedDoltShouldReuseExisting(existingPort int, requestedPort string) bool {
	if existingPort <= 0 {
		return false
	}
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort == "" {
		return true
	}
	return strconv.Itoa(existingPort) != requestedPort
}

func recoverManagedDoltObservedRebindPossible(cityPath, requestedPort string) bool {
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort == "" {
		return true
	}
	return recoverManagedDoltObservedPort(cityPath, requestedPort) != ""
}

// recoverManagedDoltObservedPort returns a live-state port different from the
// requested port. Provider state can lag a scope watchdog rebind, so probing
// only the requested port would miss the healthy managed server and start a
// second recovery against stale endpoint state.
func recoverManagedDoltObservedPort(cityPath, requestedPort string) string {
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort == "" {
		return ""
	}
	for _, path := range []string{providerManagedDoltStatePath(cityPath), managedDoltStatePath(cityPath)} {
		state, err := readDoltRuntimeStateFile(path)
		if err != nil || !state.Running || state.PID <= 0 || state.Port <= 0 {
			continue
		}
		if strconv.Itoa(state.Port) != requestedPort {
			return strconv.Itoa(state.Port)
		}
	}
	return ""
}

func recoverManagedDoltRepairRuntimeStateForHealthyPort(cityPath, requestedPort string) error {
	owned, err := managedDoltLifecycleOwned(cityPath)
	if err != nil || !owned {
		return err
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(requestedPort))
	if err != nil || portNum <= 0 {
		return nil
	}
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return err
	}
	state := doltRuntimeState{
		Running: true,
		Port:    portNum,
		DataDir: layout.DataDir,
	}
	repaired, ok := repairedManagedDoltRuntimeState(cityPath, layout, state)
	if !ok {
		return nil
	}
	if err := writeDoltRuntimeStateFile(layout.StateFile, repaired); err != nil {
		return fmt.Errorf("repair provider dolt runtime state: %w", err)
	}
	return nil
}

func recoverManagedDoltPopulateReportFromRuntimeState(cityPath, requestedPort string, report *managedDoltRecoverReport) {
	if report == nil {
		return
	}
	for _, path := range []string{providerManagedDoltStatePath(cityPath), managedDoltStatePath(cityPath)} {
		state, err := readDoltRuntimeStateFile(path)
		if err != nil || !recoverManagedDoltRuntimeStateMatchesRequest(cityPath, requestedPort, state) {
			continue
		}
		report.HadPID = true
		report.PID = state.PID
		report.Port = state.Port
		return
	}
}

func recoverManagedDoltRuntimeStateMatchesRequest(cityPath, requestedPort string, state doltRuntimeState) bool {
	if !state.Running || state.PID <= 0 || state.Port <= 0 {
		return false
	}
	requestedPort = strings.TrimSpace(requestedPort)
	if requestedPort != "" && strconv.Itoa(state.Port) != requestedPort {
		return false
	}
	if dataDir := strings.TrimSpace(state.DataDir); dataDir != "" && !samePath(dataDir, filepath.Join(cityPath, ".beads", "dolt")) {
		return false
	}
	return true
}

func waitForManagedDoltLifecycleOrReady(ctx context.Context, cityPath, host, port, user string, lockFile *os.File, report *managedDoltRecoverReport) (bool, bool, error) {
	for {
		if report != nil {
			if ready := observeExistingManagedDoltForRecovery(ctx, cityPath, host, port, user, time.Second, report); ready {
				return true, false, nil
			}
		}
		locked, err := tryManagedDoltLifecycleLock(lockFile)
		if err != nil {
			return false, false, err
		}
		if locked {
			return false, true, nil
		}
		select {
		case <-ctx.Done():
			return false, false, fmt.Errorf("timed out waiting for concurrent managed dolt lifecycle to finish: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func observeExistingManagedDoltForRecovery(ctx context.Context, cityPath, host, port, user string, timeout time.Duration, report *managedDoltRecoverReport) bool {
	existing, err := boundedRecoveryProbe(ctx, func() (managedDoltExistingReport, error) {
		return assessExistingManagedDolt(cityPath, host, port, user, timeout)
	})
	if err != nil {
		return false
	}
	if report != nil {
		if existing.ManagedPID > 0 {
			report.HadPID = true
			report.PID = existing.ManagedPID
		}
		if existing.StatePort > 0 {
			report.Port = existing.StatePort
		}
	}
	if !existing.Reusable || existing.StatePort <= 0 {
		return false
	}
	if report != nil {
		report.Ready = true
		report.Healthy = true
	}
	return true
}
