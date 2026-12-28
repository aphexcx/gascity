package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// probeRuntime is a runtime whose answers a test sets. Like tmux it says "not
// running" when it cannot tell, and only its list of sessions can fail.
type probeRuntime struct {
	runtime.Provider
	running map[string]bool
	exited  map[string]bool // the agent has ended and the shell of its pane lives on
	names   []string
	listErr error
	dead    map[string]bool
	deadErr error
	block   chan struct{}
	asked   int
}

func (p *probeRuntime) IsRunning(name string) bool {
	p.asked++
	if p.block != nil {
		<-p.block
	}
	return p.running[name]
}

func (p *probeRuntime) ProcessAlive(name string, _ []string) bool {
	return p.running[name] && !p.exited[name]
}

func (p *probeRuntime) ObserveLiveness(name string, names []string) runtime.Liveness {
	return runtime.Liveness{Running: p.IsRunning(name), Alive: p.ProcessAlive(name, names)}
}

func (p *probeRuntime) ListRunning(string) ([]string, error) { return p.names, p.listErr }

func (p *probeRuntime) IsDeadRuntimeSession(name string) (bool, error) {
	return p.dead[name], p.deadErr
}

func probeOf(sp runtime.Provider) func() (runtime.Provider, error) {
	return func() (runtime.Provider, error) { return sp, nil }
}

func TestDispatchRuntimeProbeBelievesOnlyARuntimeThatAnswers(t *testing.T) {
	absent := &runtime.PartialListError{Err: errors.New("no server"), ServerAbsent: true}
	for name, tc := range map[string]struct {
		sp                     *probeRuntime
		wantRunning, wantKnown bool
	}{
		"it runs":                          {&probeRuntime{running: map[string]bool{"lane": true}}, true, true},
		"it is not in the list":            {&probeRuntime{names: []string{"lane-2"}}, false, true},
		"no server can be reached":         {&probeRuntime{listErr: absent}, false, false},
		"its agent has ended":              {&probeRuntime{running: map[string]bool{"lane": true}, exited: map[string]bool{"lane": true}}, false, true},
		"the list fails":                   {&probeRuntime{listErr: errors.New("timed out")}, false, false},
		"part of the list is missing":      {&probeRuntime{names: []string{"lane-2"}, listErr: &runtime.PartialListError{Err: errors.New("one backend failed")}}, false, false},
		"it is listed and not called dead": {&probeRuntime{names: []string{"lane"}}, false, false},
		"nobody can say if it is dead":     {&probeRuntime{names: []string{"lane"}, dead: map[string]bool{"lane": true}, deadErr: errors.New("timed out")}, false, false},
		"only its corpse is listed":        {&probeRuntime{names: []string{"lane"}, dead: map[string]bool{"lane": true}}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			probe := newDispatchRuntimeProbe(probeOf(tc.sp), time.Minute)
			for range 2 {
				if running, known := probe.running(sessionpkg.Info{SessionName: "lane"}); running != tc.wantRunning || known != tc.wantKnown {
					t.Fatalf("running, known = %v, %v; want %v, %v", running, known, tc.wantRunning, tc.wantKnown)
				}
			}
			if tc.sp.asked != 1 {
				t.Errorf("the runtime was asked %d times about one session, want once", tc.sp.asked)
			}
		})
	}

	t.Run("a runtime that hangs is asked once", func(t *testing.T) {
		sp := &probeRuntime{block: make(chan struct{})}
		probe := newDispatchRuntimeProbe(probeOf(sp), time.Millisecond)
		for _, name := range []string{"lane", "lane-2"} {
			if running, known := probe.running(sessionpkg.Info{SessionName: name}); running || known {
				t.Errorf("%s: running, known = %v, %v; want nothing known", name, running, known)
			}
		}
		close(sp.block)
		if !probe.silent {
			t.Error("the probe goes on asking a runtime that hangs")
		}
	})

	t.Run("a session the runtime cannot tell of", func(t *testing.T) {
		info := sessionpkg.Info{SessionName: "lane", Transport: "acp"}
		probe := newDispatchRuntimeProbe(probeOf(&probeRuntime{}), time.Minute)
		if running, known := probe.running(info); running || known {
			t.Errorf("tmux about an ACP session: running, known = %v, %v; want nothing known", running, known)
		}
		probe = newDispatchRuntimeProbe(probeOf(&probeRuntime{}), time.Minute)
		probe.speaksACP = true
		if running, known := probe.running(info); running || !known {
			t.Errorf("an ACP runtime about its own session: running, known = %v, %v; want it known gone", running, known)
		}
	})

	t.Run("a runtime that repairs when asked", func(t *testing.T) {
		original := buildSessionProviderByName
		t.Cleanup(func() { buildSessionProviderByName = original })
		built := 0
		buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
			built++
			return &probeRuntime{}, nil
		}
		t.Setenv("GC_SESSION", "")
		for provider, want := range map[string]int{"herdr": 0, "tmux": 1} {
			built = 0
			cfg := &config.City{Session: config.SessionConfig{Provider: provider}}
			if _, known := buildDispatchRuntimeProbe(cfg, t.TempDir())(sessionpkg.Info{SessionName: "lane"}); known != (want == 1) || built != want {
				t.Errorf("%s: known = %v after %d runtimes built, want %d", provider, known, built, want)
			}
		}
	})

	t.Run("no runtime to ask", func(t *testing.T) {
		none := func() (runtime.Provider, error) { return nil, errors.New("no such runtime") }
		if running, known := newDispatchRuntimeProbe(none, time.Minute).running(sessionpkg.Info{SessionName: "lane"}); running || known {
			t.Errorf("running, known = %v, %v; want nothing known", running, known)
		}
	})
}

func TestDispatchStatusTakesTheWordOfARunningSession(t *testing.T) {
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "sess-a", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"active", "creating"} {
		opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(
			truthClaimed("gc-1", "rig/worker-a", "sess-a"),
			makeDispatchSessionBead("sess-a", "rig/worker-a", state, map[string]string{"current_claim_bead_id": "gc-1"}),
		))
		opts.SessionRunning = newDispatchRuntimeProbe(probeOf(sp), time.Minute).running
		var out strings.Builder
		if code := runDispatchStatus(opts, &out, &out); code != 0 || strings.Contains(out.String(), "gc-1") {
			t.Errorf("state %s: gc dispatch status = %d, %q; want nothing about a ticket a running session holds", state, code, out.String())
		}
	}
}

// The pane of an agent that has ended can live on as a shell.
func TestDispatchStatusSeesThatAHoldersAgentHasEnded(t *testing.T) {
	sp := &probeRuntime{running: map[string]bool{"sess-a": true}, exited: map[string]bool{"sess-a": true}}
	for state, want := range map[string]string{
		"active":   "holder_gone: gc-1 in progress under sess-a (not live: ",
		"creating": "holder_starting: gc-1 in progress under sess-a (still starting) after 600 s",
	} {
		opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(
			truthClaimed("gc-1", "rig/worker-a", "sess-a"),
			makeDispatchSessionBead("sess-a", "rig/worker-a", state, map[string]string{"current_claim_bead_id": "gc-1"}),
		))
		opts.SessionRunning = newDispatchRuntimeProbe(probeOf(sp), time.Minute).running
		if got := truthStatus(t, opts); len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Errorf("state %s: status lines = %q, want one %q", state, got, want)
		}
	}
}

// The checks that repair and send on a session's record do not ask the runtime.
func TestDispatchSessionIsLiveStaysTheRecordsWord(t *testing.T) {
	for state, want := range map[string]bool{"active": true, "creating": true, "start-pending": true, "asleep": false, "suspended": false} {
		if got := dispatchSessionIsLive(sessionpkg.Info{ID: "sess-a", MetadataState: state}); got != want {
			t.Errorf("dispatchSessionIsLive(%s) = %v, want %v", state, got, want)
		}
	}
}
