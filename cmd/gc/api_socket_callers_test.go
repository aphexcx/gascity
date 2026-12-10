//go:build (linux && !android) || (darwin && !ios)

package main

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// tcpAddressHelpers are the cmd/gc identifiers that name or dial the API's
// TCP port. Any .PortOrDefault selector (only supervisor.Section has one) is
// counted with them.
var tcpAddressHelpers = map[string]bool{
	"supervisorAPIBaseURL":     true,
	"supervisorAPIBaseURLHook": true,
	"standaloneAPIBaseURL":     true,
	"newHTTPSupervisorClient":  true,
}

// tcpAddressUsesAllowed lists every non-test declaration, as
// "path:declaration", that may still use a TCP address helper, and why.
var tcpAddressUsesAllowed = map[string]string{
	"cmd/gc/cmd_dashboard.go:resolveDashboardAPI":                     "the dashboard's browser address",
	"cmd/gc/sling_dashboard_link.go:slingDashboardURL":                "the sling's dashboard link, a browser address",
	"cmd/gc/supervisor_dashboard.go:printDashboardStartHint":          "the dashboard's browser address, printed at start",
	"cmd/gc/cmd_supervisor.go:runSupervisor":                          "the supervisor's own TCP listener, a server and not a caller",
	"cmd/gc/api_socket.go:supervisorAPIEndpoint":                      "the socket-first resolver: TCP only with no socket there, while the setting is on",
	"cmd/gc/cmd_supervisor_city.go:supervisorAPIBaseURL":              "the TCP address helper itself",
	"cmd/gc/api_socket.go:standaloneAPIEndpoint":                      "the same resolver, for a standalone controller",
	"cmd/gc/cmd_reload.go:supervisorAPIBaseURLHook":                   "the hook's own binding",
	"cmd/gc/effective_api_url.go:effectiveAPIBaseURLHook":             "GC_API_BASE_URL, the address handed to child processes while the setting is on",
	"cmd/gc/effective_api_url.go:resolveEffectiveAPIURL":              "GC_API_BASE_URL, the address handed to child processes while the setting is on",
	"cmd/gc/cmd_events.go:matchesLocalSupervisorAPI":                  "compares an --api URL the user typed with the old port",
	"internal/api/effective_api_url.go:configEffectiveAPIBaseURLHook": "the config view's effective API URL, an address shown to others",
	"internal/doctor/checks_supervisor_http.go:legacyTCPURL":          "gc doctor's TCP check, used only with no socket there, while the setting is on",
}

// TestGCCommandsReachTheAPIWithoutItsTCPPort keeps gc's own commands on the
// API socket: no non-test code outside the allow-list above names the API's
// TCP address, and no allow-list entry is left without a use.
func TestGCCommandsReachTheAPIWithoutItsTCPPort(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	used := map[string]bool{}
	var stray []string
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "testdata" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
			if strings.HasPrefix(rel, "internal/supervisor/") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			cmdGC := strings.HasPrefix(rel, "cmd/gc/") && !strings.Contains(strings.TrimPrefix(rel, "cmd/gc/"), "/")
			for _, decl := range file.Decls {
				for _, use := range declUses(decl) {
					name := use.name
					ast.Inspect(use.node, func(n ast.Node) bool {
						what := ""
						switch x := n.(type) {
						case *ast.Ident:
							if cmdGC && tcpAddressHelpers[x.Name] {
								what = x.Name
							}
						case *ast.SelectorExpr:
							if x.Sel.Name == "PortOrDefault" {
								what = "PortOrDefault"
							}
						}
						if what == "" {
							return true
						}
						key := rel + ":" + name
						if _, ok := tcpAddressUsesAllowed[key]; ok {
							used[key] = true
							return true
						}
						stray = append(stray, fset.Position(n.Pos()).String()+" ("+key+") uses "+what)
						return true
					})
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scanning %s: %v", top, err)
		}
	}
	sort.Strings(stray)
	if len(stray) > 0 {
		t.Errorf("non-test code outside the allow-list uses the API's TCP address; gc's own commands must reach the API through its socket:\n%s", strings.Join(stray, "\n"))
	}
	for key := range tcpAddressUsesAllowed {
		if !used[key] {
			t.Errorf("allow-list entry %s has no TCP address use left; remove it", key)
		}
	}
}

// namedNode is a node whose references count as uses by the named top-level
// declaration.
type namedNode struct {
	name string
	node ast.Node
}

// declUses returns a top-level declaration's nodes, each with the name its
// uses count against: a function's body, or each var's values by that var.
func declUses(decl ast.Decl) []namedNode {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Body == nil {
			return nil
		}
		return []namedNode{{name: d.Name.Name, node: d.Body}}
	case *ast.GenDecl:
		var out []namedNode
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) == 0 {
				continue
			}
			for i, v := range vs.Values {
				name := vs.Names[0].Name
				if i < len(vs.Names) {
					name = vs.Names[i].Name
				}
				out = append(out, namedNode{name: name, node: v})
			}
		}
		return out
	}
	return nil
}

// driftOverSocketOnly serves a supervisor API that reports buildID on the
// owner-only socket alone (legacy_tcp_listener = false, and nothing listens on
// its port), makes that supervisor look alive, and makes the local build
// differ. It returns a city path for runStartDriftCheck.
func driftOverSocketOnly(t *testing.T, buildID string) string {
	t.Helper()
	gcHome := shortTempDir(t, "gc-home-")
	t.Setenv("GC_HOME", gcHome)
	t.Setenv("XDG_RUNTIME_DIR", shortTempDir(t, "gc-run-"))
	t.Setenv("GC_DOLT", "skip")
	t.Setenv(apisocket.EnvVar, "")
	if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nport = 1\nlegacy_tcp_listener = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sm := api.NewSupervisorMux(fakeDashResolver{}, nil, false, "test", buildID, time.Now())
	lis, _, err := apisocket.Listen(apisocket.SupervisorFolder(gcHome), nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	go sm.Serve(lis) //nolint:errcheck
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sm.Shutdown(ctx)
	})

	oldAlive, oldReadExe, oldActive, oldHelpers := supervisorAliveHook, readSupervisorExePathHook, supervisorSystemctlActive, restartHelpersHook
	oldCommit, oldDry, oldNoAR := commit, dryRunMode, noAutoRestartMode
	t.Cleanup(func() {
		supervisorAliveHook, readSupervisorExePathHook, supervisorSystemctlActive, restartHelpersHook = oldAlive, oldReadExe, oldActive, oldHelpers
		commit, dryRunMode, noAutoRestartMode = oldCommit, oldDry, oldNoAR
	})
	supervisorAliveHook = os.Getpid
	readSupervisorExePathHook = func(int) (string, error) { return "/tmp/gc-test-supervisor", nil }
	supervisorSystemctlActive = func(string) bool { return false }
	restartHelpersHook = func() restartHelpers {
		t.Error("the drift check restarted the supervisor; this test turns auto-restart off")
		return restartHelpers{}
	}
	commit = "new-build"
	return t.TempDir()
}

func TestStartDriftCheckReportsDriftOverTheSocketWithTCPOff(t *testing.T) {
	cityPath := driftOverSocketOnly(t, "old-build")
	dryRunMode, noAutoRestartMode = false, true

	var stdout, stderr bytes.Buffer
	code, cont := runStartDriftCheck(cityPath, &stdout, &stderr)
	if code != 1 || cont {
		t.Fatalf("runStartDriftCheck = (%d, %v), want (1, false); stdout=%q stderr=%q", code, cont, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "Drift detected:") || !strings.Contains(stderr.String(), "old-build") {
		t.Fatalf("stderr = %q, want the drift report naming the supervisor's build", stderr.String())
	}
}

func TestStartDriftCheckDryRunReportsOverTheSocketWithTCPOff(t *testing.T) {
	cityPath := driftOverSocketOnly(t, "old-build")
	dryRunMode, noAutoRestartMode = true, false

	var stdout, stderr bytes.Buffer
	code, cont := runStartDriftCheck(cityPath, &stdout, &stderr)
	if code != 0 || cont {
		t.Fatalf("runStartDriftCheck = (%d, %v), want (0, false); stdout=%q stderr=%q", code, cont, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Drift detected:") || !strings.Contains(stdout.String(), "--dry-run") {
		t.Fatalf("stdout = %q, want the drift report and the dry-run line", stdout.String())
	}
}

// TestDashboardNeverAsksToStartASupervisorThatRuns pins that, with the TCP
// listener off, gc dashboard serves through the running supervisor's socket
// and asks for no TCP listener; and that a running supervisor whose socket is
// not there is named as running, never as one to start.
func TestDashboardNeverAsksToStartASupervisorThatRuns(t *testing.T) {
	supervisorOnSocketOnly(t)
	t.Chdir(t.TempDir())
	stubDashboardTerminal(t, true)

	run := startDashboard(t, "--no-open")
	run.address(t)
	if err := run.stop(t); err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if out := run.stdout.String(); strings.Contains(out, "start it with") || strings.Contains(out, "legacy_tcp_listener") {
		t.Fatalf("gc dashboard on a socket-only supervisor printed %q, want the address and no setting or start hint", out)
	}

	// The same running supervisor, as if started before its socket existed.
	t.Setenv("GC_HOME", shortTempDir(t, "gc-home-"))
	if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nport = 1\nlegacy_tcp_listener = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runDashboardToEnd(t)
	if err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if strings.Contains(stdout, "start it with") || !strings.Contains(stdout, "supervisor runs") || !strings.Contains(stdout, supervisorAPISocketPath()) {
		t.Fatalf("gc dashboard with a running supervisor and no socket printed %q, want it named as running with the socket's path", stdout)
	}
}

func TestStatusNamesTheAPISocketWithTCPOff(t *testing.T) {
	cityPath, socketPath := supervisorOnSocketOnly(t)
	cfg := &config.City{Workspace: config.Workspace{Name: "bright-lights"}}

	snapshot := collectCityStatusSnapshot(runtime.NewFake(), cfg, cityPath, beads.NewMemStore(), io.Discard)
	var stdout bytes.Buffer
	renderCityStatusText(snapshot, newFakeDrainOps(), &stdout)
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.Contains(line, "API:") && strings.Contains(line, socketPath) {
			return
		}
	}
	t.Fatalf("gc status = %q, want an API line naming the socket %s", stdout.String(), socketPath)
}

// apiSocketProbeService returns a proxy_process service whose command records
// the GC_API_SOCKET it was started with in the returned file.
func apiSocketProbeService(t *testing.T) (config.Service, string) {
	t.Helper()
	dir := shortTempDir(t, "gc-svc-")
	out := filepath.Join(dir, "api-socket.txt")
	script := filepath.Join(dir, "probe.sh")
	body := "#!/bin/sh\nprintf '%s\\n' \"${GC_API_SOCKET:-unset}\" > " + strconv.Quote(out) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return config.Service{
		Name:    "probe",
		Kind:    "proxy_process",
		Process: config.ServiceProcessConfig{Command: []string{script}},
	}, out
}

func TestStandaloneControllerHandsItsAPISocketToTheServicesItStarts(t *testing.T) {
	svc, out := apiSocketProbeService(t)
	off := false
	dir, _, stderr := startStandaloneControllerWithAPI(t, &off, svc)
	want := apisocket.Path(apisocket.CityFolder(dir))

	var got string
	awaitCond(t, func() bool {
		data, err := os.ReadFile(out)
		got = string(data)
		return err == nil && strings.HasSuffix(got, "\n")
	}, "the service's record of GC_API_SOCKET")
	if strings.TrimSpace(got) != want {
		t.Fatalf("the service started with GC_API_SOCKET = %q, want the city's socket %q; stderr=%q", strings.TrimSpace(got), want, stderr.String())
	}
}

func TestStandaloneControllerRefusingItsAPISocketFolderStartsNoService(t *testing.T) {
	svc, out := apiSocketProbeService(t)
	off := false
	dir, _, run := standaloneAPICity(t, &off, svc)
	folder := apisocket.CityFolder(dir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr lockedBuffer
	if code := run(&stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), folder) {
		t.Fatalf("runController = %d, want 1 with a refusal naming %s; stderr=%q", code, folder, stderr.String())
	}
	if data, err := os.ReadFile(out); err == nil {
		t.Fatalf("a service was started before the socket folder was refused (it saw GC_API_SOCKET = %q)", strings.TrimSpace(string(data)))
	}
}

// TestSecondSupervisorOnOneHomeLeavesTheFirstsAPISocket keeps a live
// supervisor's API socket when a second supervisor starts on the same gc home.
// In a test binary the runtime folder is the (isolated) gc home, so the second
// is also refused by the supervisor lock; the API socket's own lock is pinned
// by the apisocket tests.
func TestSecondSupervisorOnOneHomeLeavesTheFirstsAPISocket(t *testing.T) {
	first := startTestSupervisor(t, "legacy_tcp_listener = false\n")
	path := first.socketPath()
	if !apisocket.Present(path) {
		t.Fatalf("the first supervisor serves no socket at %s; stderr=%q", path, first.stderr.String())
	}

	second := runTestSupervisor(t, first.gcHome, first.port)
	if code := second.stop(t); code == 0 {
		t.Fatalf("a second supervisor on the same gc home started; stderr=%q", second.stderr.String())
	}
	if _, err := api.NewSocketClient(path).ListCities(); err != nil {
		t.Fatalf("the first supervisor's socket no longer answers: %v; second stderr=%q", err, second.stderr.String())
	}
}
