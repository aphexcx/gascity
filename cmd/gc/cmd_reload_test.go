package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
)

func TestCmdReloadDryRunExplainsOlderController(t *testing.T) {
	dir := t.TempDir()
	writeTemplateResolveCityConfig(t, dir, "file")
	var legacy controllerIdentityReply
	if err := json.Unmarshal([]byte(`{"pid":42,"hosting_mode":"standalone"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	oldIdentity, oldSend := controllerIdentityHook, sendReloadControlRequestHook
	t.Cleanup(func() {
		controllerIdentityHook, sendReloadControlRequestHook = oldIdentity, oldSend
	})
	controllerIdentityHook = func(string) controllerIdentityReply { return legacy }
	sendReloadControlRequestHook = sendReloadControlRequest
	var stdout, stderr bytes.Buffer
	code := cmdReload([]string{dir}, false, false, true, false, "5m", false, &stdout, &stderr)
	want := "gc reload: the running controller predates reload previews; restart it on this build\n"
	if code != 1 || stderr.String() != want || stdout.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q, want %q", code, stdout.String(), stderr.String(), want)
	}
}

func TestCmdReloadNoChangePrintsRevision(t *testing.T) {
	dir := t.TempDir()
	writeCityTOML(t, dir, "test", "worker")
	oldSend := sendReloadControlRequestHook
	t.Cleanup(func() { sendReloadControlRequestHook = oldSend })
	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{
			Outcome: reloadOutcomeNoChange, Message: "No config changes detected.",
			Revision: "abcdef1234567890",
		}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "5m", false, &stdout, &stderr); code != 0 {
		t.Fatalf("reload exit=%d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "rev abcdef123456") {
		t.Fatalf("no-change reply must identify the applied revision: %q", stdout.String())
	}
}

func TestCmdReloadApplied(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-cli-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(cityPath string, req reloadControlRequest) (reloadControlReply, error) {
		if !samePath(cityPath, dir) {
			t.Fatalf("cityPath = %q, want %q", cityPath, canonicalTestPath(dir))
		}
		if !req.Wait || req.Timeout != "30s" {
			t.Fatalf("req = %+v, want wait=true timeout=30s", req)
		}
		return reloadControlReply{
			Outcome:  reloadOutcomeApplied,
			Message:  "Config reloaded: 1 agents, 0 rigs (rev abc123def456)",
			Revision: "abc123def4567890",
			Warnings: []string{"service reload: boom"},
		}, nil
	}
	reloadUnavailableMessageHook = func(string) string { return "" }

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "30s", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdReload = %d; stderr=%s", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "Config reloaded: 1 agents, 0 rigs (rev abc123def456)" {
		t.Fatalf("stdout = %q", got)
	}
	if got := strings.TrimSpace(stderr.String()); got != "gc reload: warning: service reload: boom" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestCmdReloadShowsIncompletePreviewWarningBeforeResult(t *testing.T) {
	dir := t.TempDir()
	writeCityTOML(t, dir, "test", "worker")
	oldSend := sendReloadControlRequestHook
	t.Cleanup(func() { sendReloadControlRequestHook = oldSend })
	var stdout, stderr bytes.Buffer
	sendReloadControlRequestHook = func(_ string, req reloadControlRequest) (reloadControlReply, error) {
		req.onProgress(reloadControlReply{
			Outcome: reloadOutcomeProgress, Changes: []reloadChange{},
			Warnings: []string{"reload preview incomplete: session snapshot unavailable"},
		})
		if !strings.Contains(stderr.String(), "reload preview incomplete: session snapshot unavailable") {
			t.Errorf("pre-apply warning missing: %q", stderr.String())
		}
		return reloadControlReply{
			Outcome: reloadOutcomeApplied, Revision: "current-rev",
			Warnings: []string{"reload preview incomplete: session snapshot unavailable"},
		}, nil
	}
	if code := cmdReload([]string{dir}, false, false, false, false, "5m", false, &stdout, &stderr); code != 0 {
		t.Fatalf("reload exit=%d: %s", code, stderr.String())
	}
	if count := strings.Count(stderr.String(), "reload preview incomplete:"); count != 1 {
		t.Fatalf("preview warning printed %d times: %q", count, stderr.String())
	}
}

func TestCmdReloadJSONApplied(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-json-cli-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(_ string, _ reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{
			Outcome:  reloadOutcomeApplied,
			Message:  "Config reloaded",
			Revision: "abc123def4567890",
			Changes:  []reloadChange{{Kind: "service", Name: "adapter", Action: "restart", Reasons: []string{"pack source changed"}}},
		}, nil
	}
	reloadUnavailableMessageHook = func(string) string { return "" }

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, true, "30s", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdReload = %d; stderr=%s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q", stderr.String())
	}
	var got lifecycleActionJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if got.SchemaVersion != "1" || !got.OK || got.Command != "reload" || got.Outcome != "applied" || got.Revision != "abc123def4567890" {
		t.Fatalf("payload = %+v", got)
	}
	if got.Async == nil || *got.Async || got.Soft == nil || *got.Soft {
		t.Fatalf("async/soft = %v/%v, want false/false", got.Async, got.Soft)
	}
	if len(got.Changes) != 1 || got.Changes[0].Name != "adapter" {
		t.Fatalf("reload changes missing from JSON: %+v", got)
	}
	validateJSONAgainstResultSchema(t, []string{"reload"}, stdout.Bytes())
}

func TestCmdReloadJSONFailurePreservesCurrentRevision(t *testing.T) {
	dir := t.TempDir()
	writeCityTOML(t, dir, "test", "worker")
	oldSend := sendReloadControlRequestHook
	t.Cleanup(func() { sendReloadControlRequestHook = oldSend })
	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{Outcome: reloadOutcomeFailed, Revision: "current-rev", Error: "invalid config"}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, true, "5m", false, &stdout, &stderr); code != 1 {
		t.Fatalf("failure exit=%d", code)
	}
	var got reloadFailureJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Revision != "current-rev" || got.Error.Message != "invalid config" || got.Error.ExitCode != 1 {
		t.Fatalf("failure=%+v", got)
	}
}

func TestCmdReloadSoftPrintsAcceptedDriftCount(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-soft-cli-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	accepted := 2
	sendReloadControlRequestHook = func(cityPath string, req reloadControlRequest) (reloadControlReply, error) {
		if !samePath(cityPath, dir) {
			t.Fatalf("cityPath = %q, want %q", cityPath, canonicalTestPath(dir))
		}
		if !req.Soft {
			t.Fatalf("req.Soft = false, want true")
		}
		return reloadControlReply{
			Outcome:               reloadOutcomeApplied,
			Message:               "Config reloaded: 1 agents, 0 rigs (rev abc123def456)",
			Revision:              "abc123def4567890",
			AcceptedDriftCount:    &accepted,
			AcceptedDriftSessions: []string{"worker-1", "worker-2"},
		}, nil
	}
	reloadUnavailableMessageHook = func(string) string { return "" }

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, true, false, false, "30s", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdReload = %d; stderr=%s", code, stderr.String())
	}
	wantStdout := "Config reloaded: 1 agents, 0 rigs (rev abc123def456)\nsoft reload: accepted config drift on 2 session(s): worker-1, worker-2"
	if got := strings.TrimSpace(stdout.String()); got != wantStdout {
		t.Fatalf("stdout = %q, want %q", got, wantStdout)
	}
	if got := strings.TrimSpace(stderr.String()); got != "" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestReloadDryRunUsesDedicatedControlVerb(t *testing.T) {
	command, err := marshalReloadControlCommand(reloadControlRequest{Wait: true, DryRun: true, Timeout: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(command, "reload-preview:") || strings.HasPrefix(command, "reload:") {
		t.Fatalf("dry run must be rejected by older controllers, not applied: %q", command)
	}
}

func TestCmdReloadDryRunOutputsPlanAndExitStatus(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			dir := t.TempDir()
			writeCityTOML(t, dir, "test", "worker")
			oldSend := sendReloadControlRequestHook
			t.Cleanup(func() { sendReloadControlRequestHook = oldSend })
			sendReloadControlRequestHook = func(_ string, req reloadControlRequest) (reloadControlReply, error) {
				if !req.DryRun || !req.Wait || !req.Soft {
					t.Fatalf("dry-run request=%+v", req)
				}
				if invalid {
					return reloadControlReply{Outcome: reloadOutcomeFailed, Revision: "current1234567", Error: "parsing city.toml: invalid config"}, nil
				}
				return reloadControlReply{Outcome: reloadOutcomePreview, Revision: "current1234567", TargetRevision: "target1234567", Changes: []reloadChange{
					{Kind: "service", Name: "adapter", Action: "restart", Reasons: []string{"command changed"}},
					{Kind: "session", Name: "worker-1", Action: "accept", Reasons: []string{"template hash changed"}},
				}}, nil
			}
			var stdout, stderr bytes.Buffer
			cmd := newReloadCmd(&stdout, &stderr)
			cmd.SetArgs([]string{dir, "--dry-run", "--soft"})
			err := cmd.Execute()
			if invalid {
				if err == nil || !strings.Contains(stderr.String(), "invalid config") || !strings.Contains(stderr.String(), "current12345") {
					t.Fatalf("invalid preview err=%v stderr=%s", err, stderr.String())
				}
			} else if err != nil || !strings.Contains(stdout.String(), "service adapter: restart") || !strings.Contains(stdout.String(), "session worker-1: accept") {
				t.Fatalf("preview err=%v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
			}
		})
	}
}

func TestReloadCompletionStreamsPlanProgressThenResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		req := reloadRequest{timeout: 2 * time.Minute, doneCh: make(chan reloadControlReply, 1), progressCh: make(chan reloadControlReply, 1)}
		req.progressCh <- reloadControlReply{Outcome: reloadOutcomeProgress, Changes: []reloadChange{{Kind: "service", Name: "adapter", Action: "restart"}}}
		started := time.Now()
		progress := time.NewTicker(30 * time.Second)
		defer progress.Stop()
		go func() {
			defer func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
			}()
			waitReloadCompletion(server, req, "current-rev", started, progress.C)
		}()
		decoder := json.NewDecoder(client)
		var reply reloadControlReply
		if err := decoder.Decode(&reply); err != nil || len(reply.Changes) != 1 {
			t.Fatalf("plan=%+v err=%v", reply, err)
		}
		reply = reloadControlReply{}
		if err := decoder.Decode(&reply); err != nil || reply.Message != "reload accepted, tick running, 30 s" {
			t.Fatalf("progress=%+v err=%v", reply, err)
		}
		req.doneCh <- reloadControlReply{Outcome: reloadOutcomeApplied, Revision: "new-rev"}
		reply = reloadControlReply{}
		if err := decoder.Decode(&reply); err != nil || reply.Outcome != reloadOutcomeApplied || reply.Revision != "new-rev" {
			t.Fatalf("final=%+v err=%v", reply, err)
		}
	})
}

func TestReloadWaitingProgressDoesNotClaimAcceptance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		requests := make(chan reloadRequest)
		go func() {
			defer func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
			}()
			handleReloadSocketCmd(server, `{"wait":true,"timeout":"5m","progress":true}`, requests)
		}()
		decoder := json.NewDecoder(client)
		var reply reloadControlReply
		if err := decoder.Decode(&reply); err != nil || reply.Outcome != reloadOutcomeProgress || !strings.Contains(reply.Message, "waiting for controller") {
			t.Fatalf("pre-acceptance progress=%+v err=%v", reply, err)
		}
		req := <-requests
		req.acceptedCh <- reloadControlReply{Outcome: reloadOutcomeAccepted, Revision: "current-rev"}
		req.doneCh <- reloadControlReply{Outcome: reloadOutcomeNoChange, Revision: "current-rev"}
		if err := decoder.Decode(&reply); err != nil || reply.Outcome != reloadOutcomeNoChange {
			t.Fatalf("final=%+v err=%v", reply, err)
		}
	})
}

func TestReloadProgressKeepsCadenceAcrossAcceptance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		requests := make(chan reloadRequest)
		started := time.Now()
		go func() {
			defer func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
			}()
			handleReloadSocketCmd(server, `{"wait":true,"timeout":"5m","progress":true}`, requests)
		}()
		synctest.Wait()
		acceptAt := time.NewTimer(29 * time.Second)
		defer acceptAt.Stop()
		<-acceptAt.C
		req := <-requests
		req.acceptedCh <- reloadControlReply{Outcome: reloadOutcomeAccepted, Revision: "current-rev"}
		decoder := json.NewDecoder(client)
		var reply reloadControlReply
		if err := decoder.Decode(&reply); err != nil || reply.Message != "reload accepted, tick running, 30 s" {
			t.Fatalf("progress=%+v err=%v", reply, err)
		}
		if elapsed := time.Since(started); elapsed != 30*time.Second {
			t.Errorf("first progress after %s, want 30s", elapsed)
		}
		req.doneCh <- reloadControlReply{Outcome: reloadOutcomeNoChange, Revision: "current-rev"}
		if err := decoder.Decode(&reply); err != nil || reply.Outcome != reloadOutcomeNoChange {
			t.Fatalf("final=%+v err=%v", reply, err)
		}
	})
}

func TestReloadControlReplyOmitsAcceptedDriftCountByDefault(t *testing.T) {
	data, err := json.Marshal(reloadControlReply{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(data), "accepted_drift_count") {
		t.Fatalf("zero-value reloadControlReply JSON = %s, want accepted_drift_count omitted", data)
	}
}

func TestCmdReloadAsyncExplicitTimeoutInvalid(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-flags-")
	writeCityTOML(t, dir, "test", "mayor")

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, true, false, false, false, "30s", true, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdReload = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "--async and --timeout cannot be used together") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestCmdReloadControllerUnavailableUsesRicherMessage(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-unavail-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{}, controllerCommandError{
			op:           "connecting to controller",
			err:          errors.New("dial failed"),
			unavailable:  true,
			unresponsive: false,
		}
	}
	reloadUnavailableMessageHook = func(string) string {
		return "city failed to start under supervisor: fetching packs: auth denied"
	}

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "5s", true, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdReload = %d, want 1", code)
	}
	if got := strings.TrimSpace(stderr.String()); got != "gc reload: city failed to start under supervisor: fetching packs: auth denied: connecting to controller: dial failed" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestCmdReloadControllerUnresponsiveUsesRicherMessage(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-unresponsive-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{}, controllerCommandError{
			op:           "reading response",
			err:          errors.New("i/o timeout"),
			unresponsive: true,
		}
	}
	reloadUnavailableMessageHook = func(string) string {
		return "controller is running but not responding"
	}

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "5s", true, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdReload = %d, want 1", code)
	}
	if got := strings.TrimSpace(stderr.String()); got != "gc reload: controller is running but not responding: reading response: i/o timeout" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestCmdReloadPreservesProtocolErrors(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-protocol-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{}, errors.New("parsing response: invalid character 'o' in literal null")
	}
	reloadUnavailableMessageHook = func(string) string {
		return "city is still starting under supervisor"
	}

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "5s", true, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdReload = %d, want 1", code)
	}
	if got := strings.TrimSpace(stderr.String()); got != "gc reload: parsing response: invalid character 'o' in literal null" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestCmdReloadFailedReplyPrintsWarnings(t *testing.T) {
	dir := shortSocketTempDir(t, "gc-reload-failed-warnings-")
	writeCityTOML(t, dir, "test", "mayor")

	oldSend := sendReloadControlRequestHook
	oldUnavailable := reloadUnavailableMessageHook
	t.Cleanup(func() {
		sendReloadControlRequestHook = oldSend
		reloadUnavailableMessageHook = oldUnavailable
	})

	sendReloadControlRequestHook = func(string, reloadControlRequest) (reloadControlReply, error) {
		return reloadControlReply{
			Outcome: reloadOutcomeFailed,
			Warnings: []string{
				`workspace.install_agent_hooks redefined by "override.toml"`,
			},
			Error: "strict mode: 1 collision warning(s)",
		}, nil
	}
	reloadUnavailableMessageHook = func(string) string { return "" }

	var stdout, stderr bytes.Buffer
	if code := cmdReload([]string{dir}, false, false, false, false, "5s", true, &stdout, &stderr); code != 1 {
		t.Fatalf("cmdReload = %d, want 1", code)
	}
	got := stderr.String()
	if !strings.Contains(got, `gc reload: warning: workspace.install_agent_hooks redefined by "override.toml"`) {
		t.Fatalf("stderr = %q, want warning detail", got)
	}
	if !strings.Contains(got, "strict mode: 1 collision warning(s)") {
		t.Fatalf("stderr = %q, want strict error", got)
	}
}

func TestHandleReloadSocketCmdAsyncAccepted(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)
	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":false}`, reloadReqCh)
		close(done)
	}()

	req := <-reloadReqCh
	if req.wait {
		t.Fatal("req.wait = true, want false")
	}
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeAccepted {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeAccepted)
	}
	if reply.Message != "Reload requested." {
		t.Fatalf("reply.Message = %q", reply.Message)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
}

func TestHandleReloadSocketCmdPropagatesSoft(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)
	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":false,"soft":true}`, reloadReqCh)
		close(done)
	}()

	req := <-reloadReqCh
	if !req.soft {
		t.Fatal("req.soft = false, want true")
	}
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeAccepted {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeAccepted)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
}

func TestHandleReloadSocketCmdAsyncIgnoresInvalidTimeout(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)
	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":false,"timeout":"bad"}`, reloadReqCh)
		close(done)
	}()

	req := <-reloadReqCh
	if req.wait {
		t.Fatal("req.wait = true, want false")
	}
	if req.timeout != 0 {
		t.Fatalf("req.timeout = %s, want 0 for async request", req.timeout)
	}
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeAccepted {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeAccepted)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
}

func TestHandleReloadSocketCmdSyncTimeout(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)
	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":true,"timeout":"20ms"}`, reloadReqCh)
		close(done)
	}()

	req := <-reloadReqCh
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeTimeout {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeTimeout)
	}
	if !strings.Contains(reply.Message, "may still complete later") {
		t.Fatalf("reply.Message = %q", reply.Message)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
}

func TestHandleReloadSocketCmdBusyOnAcceptTimeout(t *testing.T) {
	oldAccept := controllerReloadAcceptTimeout
	controllerReloadAcceptTimeout = 20 * time.Millisecond
	t.Cleanup(func() { controllerReloadAcceptTimeout = oldAccept })

	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)

	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":false}`, reloadReqCh)
		close(done)
	}()

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeBusy {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeBusy)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
	select {
	case req := <-reloadReqCh:
		t.Fatalf("unexpected queued reload request after busy reply: %+v", req)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHandleReloadSocketCmdWaitsForAcceptedAfterHandoff(t *testing.T) {
	oldAccept := controllerReloadAcceptTimeout
	controllerReloadAcceptTimeout = 200 * time.Millisecond
	t.Cleanup(func() { controllerReloadAcceptTimeout = oldAccept })

	server, client := net.Pipe()
	defer client.Close() //nolint:errcheck

	reloadReqCh := make(chan reloadRequest)
	done := make(chan struct{})
	go func() {
		handleReloadSocketCmd(server, `{"wait":false}`, reloadReqCh)
		close(done)
	}()

	time.Sleep(180 * time.Millisecond)
	req := <-reloadReqCh
	time.Sleep(50 * time.Millisecond)
	req.acceptedCh <- reloadControlReply{
		Outcome: reloadOutcomeAccepted,
		Message: "Reload requested.",
	}

	reply := readReloadSocketReply(t, client)
	if reply.Outcome != reloadOutcomeAccepted {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeAccepted)
	}

	client.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reload socket handler did not exit")
	}
}

func TestControllerReloadAcceptTimeoutDefault(t *testing.T) {
	if controllerReloadAcceptTimeout != 60*time.Second {
		t.Fatalf("controllerReloadAcceptTimeout = %s, want 60s", controllerReloadAcceptTimeout)
	}
}

func TestReloadControlReadTimeoutAsyncOutlastsAcceptAndAckWindow(t *testing.T) {
	readTimeout, err := reloadControlReadTimeout(reloadControlRequest{Wait: false})
	if err != nil {
		t.Fatal(err)
	}
	if readTimeout <= 15*time.Second {
		t.Fatalf("async read timeout = %s, want above old 15s client deadline", readTimeout)
	}
	if wantMin := 2*controllerReloadAcceptTimeout + 5*time.Second; readTimeout <= wantMin {
		t.Fatalf("async read timeout = %s, want above controller window %s", readTimeout, wantMin)
	}
}

func TestReloadControlReadTimeoutWaitIncludesRequestedTimeout(t *testing.T) {
	oldAccept := controllerReloadAcceptTimeout
	controllerReloadAcceptTimeout = 20 * time.Millisecond
	t.Cleanup(func() { controllerReloadAcceptTimeout = oldAccept })

	readTimeout, err := reloadControlReadTimeout(reloadControlRequest{Wait: true, Timeout: "40ms"})
	if err != nil {
		t.Fatal(err)
	}
	want := 2*controllerReloadAcceptTimeout + 40*time.Millisecond + 10*time.Second
	if readTimeout != want {
		t.Fatalf("read timeout = %s, want %s", readTimeout, want)
	}
}

func TestSendReloadControlRequestNoChange(t *testing.T) {
	skipSlowCmdGCTest(t, "starts real Dolt lifecycle")
	sp := runtime.NewFake()

	var reconcileCount atomic.Int32
	buildFn := func(c *config.City, _ runtime.Provider, _ beads.Store) DesiredStateResult {
		reconcileCount.Add(1)
		ds := make(map[string]TemplateParams)
		for _, a := range c.Agents {
			if a.Implicit {
				continue
			}
			ds[a.Name] = TemplateParams{SessionName: a.Name, TemplateName: a.Name, Command: "echo hello"}
		}
		return DesiredStateResult{State: ds}
	}

	dir := shortSocketTempDir(t, "gc-reload-no-change-")
	cleanupManagedDoltTestCity(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlPath := writeCityTOML(t, dir, "test", "mayor")
	cfg, prov, err := loadCityConfigWithBuiltinPacks(dir)
	if err != nil {
		t.Fatal(err)
	}
	applyFeatureFlags(cfg)
	configRev := config.Revision(osFS{}, prov, cfg, dir)

	var stdout, stderr bytes.Buffer
	done := make(chan struct{})
	go func() {
		runController(dir, nil, tomlPath, cfg, configRev, buildFn, nil, sp, nil, nil, nil, nil, events.Discard, nil, &stdout, &stderr)
		close(done)
	}()
	t.Cleanup(func() {
		tryStopController(dir, &bytes.Buffer{})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	waitForController(t, dir)
	awaitCond(t, func() bool { return reconcileCount.Load() >= 1 }, "initial reconcile")

	reply, err := sendReloadControlRequest(dir, reloadControlRequest{Wait: true, Timeout: "1s"})
	if err != nil {
		t.Fatalf("sendReloadControlRequest: %v", err)
	}
	if reply.Outcome != reloadOutcomeNoChange {
		t.Fatalf("reply.Outcome = %q, want %q", reply.Outcome, reloadOutcomeNoChange)
	}
	if want := fmt.Sprintf("No config changes detected. (rev %s)", shortRev(configRev)); reply.Message != want || reply.Revision != configRev {
		t.Fatalf("reply.Message = %q, revision = %q; want %q, revision = %q", reply.Message, reply.Revision, want, configRev)
	}
	// The fixture intentionally uses [[agent]] which now emits a loud v1
	// surface deprecation warning at every config load. That warning is
	// not what this test guards — filter it out so the assertion still
	// reflects "no other warnings".
	if other := warningsWithoutV1Surfaces(reply.Warnings); len(other) != 0 {
		t.Fatalf("reply.Warnings = %v, want none (besides v1-surface deprecations)", other)
	}
}

func TestReloadConfigTracedRescansOrdersWhenConfigRevisionUnchanged(t *testing.T) {
	skipSlowCmdGCTest(t, "starts real Dolt lifecycle")
	clearInheritedBeadsEnv(t)
	t.Setenv("GC_BEADS", "")

	dir := shortSocketTempDir(t, "gc-reload-orders-dynamic-")
	disableManagedDoltRecoveryForTest(t)
	cleanupManagedDoltTestCity(t, dir)
	tomlPath := filepath.Join(dir, "city.toml")
	if err := os.WriteFile(tomlPath, []byte("[workspace]\nname = \"test\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.toml"), []byte("[pack]\nname = \"test\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(pack.toml): %v", err)
	}

	result, err := tryReloadConfig(tomlPath, "test", dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := result.Cfg
	applyFeatureFlags(cfg)
	var stdout, stderr bytes.Buffer
	initialOrders, err := scanOrderSetSnapshotFS(fsys.OSFS{}, dir, cfg, &stderr, "test")
	if err != nil {
		t.Fatalf("initial order scan: %v", err)
	}
	cr := &CityRuntime{
		cityPath:           dir,
		cityName:           "test",
		configName:         "test",
		tomlPath:           tomlPath,
		configRev:          result.Revision,
		cfg:                cfg,
		sp:                 runtime.NewFake(),
		dops:               newDrainOps(runtime.NewFake()),
		od:                 buildOrderDispatcherFromOrderSet(nil, dir, cfg, initialOrders.Orders, events.Discard, &stderr),
		orderSet:           initialOrders.Orders,
		orderSetSignature:  initialOrders.Signature,
		orderRescanEnabled: true,
		rec:                events.Discard,
		stdout:             &stdout,
		stderr:             &stderr,
		logPrefix:          "gc test",
	}
	lastProviderName := cfg.Session.Provider

	ordersDir := filepath.Join(dir, "orders")
	if err := os.MkdirAll(ordersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orderPath := filepath.Join(ordersDir, "dynamic-tick.toml")
	if err := os.WriteFile(orderPath, []byte(`
[order]
exec = "true"
trigger = "cron"
schedule = "*/1 * * * *"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	reply := cr.reloadConfigTraced(context.Background(), &lastProviderName, dir, nil, reloadSourceManual)
	if reply.Outcome != reloadOutcomeApplied {
		t.Fatalf("add reply.Outcome = %q, want %q; message=%q stderr=%q",
			reply.Outcome, reloadOutcomeApplied, reply.Message, stderr.String())
	}
	if strings.Contains(reply.Message, "No config changes detected") {
		t.Fatalf("add reply.Message = %q, should not report no change", reply.Message)
	}
	if !memoryDispatcherHasOrder(cr.od, "dynamic-tick") {
		t.Fatalf("dispatcher orders after add missing dynamic-tick")
	}

	if err := os.Remove(orderPath); err != nil {
		t.Fatal(err)
	}
	reply = cr.reloadConfigTraced(context.Background(), &lastProviderName, dir, nil, reloadSourceManual)
	if reply.Outcome != reloadOutcomeApplied {
		t.Fatalf("remove reply.Outcome = %q, want %q; message=%q stderr=%q",
			reply.Outcome, reloadOutcomeApplied, reply.Message, stderr.String())
	}
	if memoryDispatcherHasOrder(cr.od, "dynamic-tick") {
		t.Fatalf("dispatcher orders after removal still contain dynamic-tick")
	}
	if !strings.Contains(stderr.String(), "orders reloaded: removed dynamic-tick") {
		t.Fatalf("stderr = %q, want removal log", stderr.String())
	}
	appliedRevision := reply.Revision
	if appliedRevision == "" {
		t.Fatal("applied reply has no revision")
	}

	reply = cr.reloadConfigTraced(context.Background(), &lastProviderName, dir, nil, reloadSourceManual)
	if reply.Outcome != reloadOutcomeNoChange {
		t.Fatalf("quiet reply.Outcome = %q, want %q; message=%q stderr=%q",
			reply.Outcome, reloadOutcomeNoChange, reply.Message, stderr.String())
	}
	if want := fmt.Sprintf("No config changes detected. (rev %s)", shortRev(appliedRevision)); reply.Message != want || reply.Revision != appliedRevision {
		t.Fatalf("quiet reply.Message = %q, revision = %q; want %q, revision = %q", reply.Message, reply.Revision, want, appliedRevision)
	}
}

func memoryDispatcherHasOrder(od orderDispatcher, name string) bool {
	m, ok := od.(*memoryOrderDispatcher)
	if !ok {
		return false
	}
	for _, a := range m.aa {
		if a.Name == name {
			return true
		}
	}
	return false
}

// warningsWithoutV1Surfaces filters out warnings produced by
// config.DetectLegacyV1Surfaces so existing tests whose fixtures use
// the deprecated v1 surfaces continue to assert on the non-v1 set.
func warningsWithoutV1Surfaces(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, w := range in {
		if config.IsLegacyV1SurfaceWarning(w) {
			continue
		}
		out = append(out, w)
	}
	return out
}

func TestSendReloadControlRequestInvalidConfig(t *testing.T) {
	skipSlowCmdGCTest(t, "starts real Dolt lifecycle")
	sp := runtime.NewFake()

	var reconcileCount atomic.Int32
	buildFn := func(c *config.City, _ runtime.Provider, _ beads.Store) DesiredStateResult {
		reconcileCount.Add(1)
		ds := make(map[string]TemplateParams)
		for _, a := range c.Agents {
			if a.Implicit {
				continue
			}
			ds[a.Name] = TemplateParams{SessionName: a.Name, TemplateName: a.Name, Command: "echo hello"}
		}
		return DesiredStateResult{State: ds}
	}

	dir := shortSocketTempDir(t, "gc-reload-invalid-")
	if err := os.MkdirAll(filepath.Join(dir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlPath := writeCityTOML(t, dir, "test", "mayor")
	disableManagedDoltRecoveryForTest(t)
	cleanupManagedDoltTestCity(t, dir)
	cfg, prov, err := loadCityConfigWithBuiltinPacks(dir)
	if err != nil {
		t.Fatal(err)
	}
	applyFeatureFlags(cfg)
	var stdout, stderr bytes.Buffer
	allOrders, err := scanAllOrders(dir, cfg, &stderr, "gc reload test")
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range allOrders {
		cfg.Orders.Skip = append(cfg.Orders.Skip, order.Name)
	}
	configRev := config.Revision(osFS{}, prov, cfg, dir)

	done := make(chan struct{})
	go func() {
		runController(dir, nil, tomlPath, cfg, configRev, buildFn, nil, sp, nil, nil, nil, nil, events.Discard, nil, &stdout, &stderr)
		close(done)
	}()
	t.Cleanup(func() {
		tryStopController(dir, &bytes.Buffer{})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	waitForController(t, dir)
	awaitCond(t, func() bool { return reconcileCount.Load() >= 1 }, "initial reconcile")

	oldDebounce := debounceDelay
	debounceDelay = 30 * time.Second
	t.Cleanup(func() {
		debounceDelay = oldDebounce
	})
	if err := os.WriteFile(tomlPath, []byte("[[[ bad toml"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdoutBeforeInvalid := stdout.String()
	var reply reloadControlReply
	deadline := time.After(45 * time.Second)
	for {
		reply, err = sendReloadControlRequest(dir, reloadControlRequest{Wait: true, Timeout: "30s"})
		if err != nil {
			t.Fatalf("sendReloadControlRequest: %v", err)
		}
		if reply.Outcome != reloadOutcomeBusy {
			break
		}
		if strings.Contains(stderr.String(), "config reload") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("reload stayed busy; last reply = %+v", reply)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	switch {
	case reply.Outcome == reloadOutcomeBusy:
		if !strings.Contains(stderr.String(), "config reload") {
			t.Fatalf("busy reload did not produce invalid config error; stderr=%q", stderr.String())
		}
	case reply.Outcome != reloadOutcomeFailed:
		t.Fatalf("reply.Outcome = %q, want %q; stdout=%q stderr=%q",
			reply.Outcome, reloadOutcomeFailed, stdout.String(), stderr.String())
	case !strings.Contains(reply.Error, "parsing city.toml"):
		t.Fatalf("reply.Error = %q", reply.Error)
	}
	if strings.Contains(strings.TrimPrefix(stdout.String(), stdoutBeforeInvalid), "Config reloaded:") {
		t.Fatalf("stdout unexpectedly contains reload success: %q", stdout.String())
	}
}

func readReloadSocketReply(t *testing.T, conn net.Conn) reloadControlReply {
	t.Helper()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			t.Fatalf("read reply: %v", err)
		}
		t.Fatal("read reply: connection closed")
	}
	var reply reloadControlReply
	if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return reply
}

func TestSupervisorCityInfoMatchesNormalizedPath(t *testing.T) {
	t.Setenv("GC_HOME", t.TempDir())

	realDir := shortSocketTempDir(t, "gc-reload-supervisor-real-")
	linkDir := filepath.Join(t.TempDir(), "city-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(supervisor.RegistryPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	if err := reg.Register(realDir, "test"); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/cities" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		payload := map[string]any{
			"items": []api.CityInfo{{
				Name:   "test",
				Path:   linkDir,
				Status: "starting_agents",
			}},
		}
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Fatalf("encode cities: %v", err)
		}
	}))
	defer server.Close()

	oldAlive := supervisorAliveHook
	oldBaseURL := supervisorAPIBaseURLHook
	t.Cleanup(func() {
		supervisorAliveHook = oldAlive
		supervisorAPIBaseURLHook = oldBaseURL
	})
	supervisorAliveHook = func() int { return 4242 }
	supervisorAPIBaseURLHook = func() (string, error) { return server.URL, nil }

	info, ok := supervisorCityInfo(realDir)
	if !ok {
		t.Fatal("supervisorCityInfo returned ok=false")
	}
	if info.Path != linkDir {
		t.Fatalf("info.Path = %q, want %q", info.Path, linkDir)
	}
}

func TestReloadConfigTracedRebuildsProviderWhenPackRuntimeCommandChanges(t *testing.T) {
	clearInheritedBeadsEnv(t)
	t.Setenv("GC_BEADS", "")
	t.Setenv("GC_SESSION", "")

	dir := shortSocketTempDir(t, "gc-reload-rt-decl-")
	disableManagedDoltRecoveryForTest(t)
	cleanupManagedDoltTestCity(t, dir)

	packDir := filepath.Join(dir, "packs", "rtpack")
	scriptsDir := filepath.Join(packDir, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	opsA := filepath.Join(t.TempDir(), "a.log")
	opsB := filepath.Join(t.TempDir(), "b.log")
	writeProbeScript := func(name, marker string) {
		t.Helper()
		script := fmt.Sprintf("#!/bin/sh\necho \"$1\" >> %q\ncase \"$1\" in is-running) echo false ;; *) exit 2 ;; esac\n", marker)
		if err := os.WriteFile(filepath.Join(scriptsDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeProbeScript("a.sh", opsA)
	writeProbeScript("b.sh", opsB)

	writePackTOML := func(command string) {
		t.Helper()
		packToml := fmt.Sprintf("[pack]\nname = \"rtpack\"\nschema = 1\n\n[runtimes.rtprov]\ncommand = %q\n", command)
		if err := os.WriteFile(filepath.Join(packDir, "pack.toml"), []byte(packToml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePackTOML("scripts/a.sh")

	tomlPath := filepath.Join(dir, "city.toml")
	cityToml := "[workspace]\nname = \"test\"\n\n[imports.rtpack]\nsource = \"packs/rtpack\"\n\n[session]\nprovider = \"rtprov\"\n"
	if err := os.WriteFile(tomlPath, []byte(cityToml), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := tryReloadConfig(tomlPath, "test", dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := result.Cfg
	applyFeatureFlags(cfg)
	var stdout, stderr bytes.Buffer
	cr := &CityRuntime{
		cityPath:   dir,
		cityName:   "test",
		configName: "test",
		tomlPath:   tomlPath,
		configRev:  result.Revision,
		cfg:        cfg,
		sp:         runtime.NewFake(),
		dops:       newDrainOps(runtime.NewFake()),
		rec:        events.Discard,
		stdout:     &stdout,
		stderr:     &stderr,
		logPrefix:  "gc test",
	}
	lastProviderName := cfg.Session.Provider

	// Same selection name, different declared command. The exec proxy
	// binds the command at construction time, so the reload must rebuild
	// the provider — otherwise every session op keeps forking the old
	// executable until a controller restart.
	writePackTOML("scripts/b.sh")

	reply := cr.reloadConfigTraced(context.Background(), &lastProviderName, dir, nil, reloadSourceManual)
	if reply.Outcome != reloadOutcomeApplied {
		t.Fatalf("reply.Outcome = %q, want %q; message=%q error=%q stderr=%q",
			reply.Outcome, reloadOutcomeApplied, reply.Message, reply.Error, stderr.String())
	}
	cr.sp.IsRunning("probe")
	if _, err := os.Stat(opsB); err != nil {
		t.Fatalf("provider still bound to the old executable after reload: %v\nstdout:\n%s", err, stdout.String())
	}
	if _, err := os.Stat(opsA); err == nil {
		data, _ := os.ReadFile(opsA)
		t.Fatalf("old executable still invoked after reload: ops=%q", data)
	}
}
