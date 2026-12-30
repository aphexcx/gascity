package beadsworkspace

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// The round-2 read of PR 210 on the workspace path: which backend the gate
// believes the library opens, which bd it judges, which refusal a workspace
// meets first, which direction a refused store's schema is named in, and
// which way out the refusal names.

// assertNoUnavailableProviderAdvice fails when a refusal sends the operator
// to a provider this binary does not register (round-2 finding 8): there is
// no "bd" storage provider, only sqlite-beads and beads-workspace.
func assertNoUnavailableProviderAdvice(t *testing.T, err error) {
	t.Helper()
	if strings.Contains(err.Error(), "bd provider") {
		t.Fatalf("refusal %q names a bd storage provider this build does not register", err.Error())
	}
}

// Round-2 finding 2: each metadata variant of the record's sequence, on a
// hosted binding with a working credential, restarted. The library applies
// the credential command before it ever reads dolt_server_user (beads
// internal/storage/dolt/open.go), infers server mode from a host that is not
// this machine when no mode is set (configfile.HostImpliesServerMode), and
// compares dolt_mode lower-cased but untrimmed (configfile.IsDoltServerMode),
// so "server " selects embedded storage.
func TestOpenEngineFollowsTheLibrarysBackendSelection(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		admitted     bool
		wantInMsg    string
	}{
		{
			name:     "server mode with a fixed dolt_server_user is still a gateway",
			config:   `{"backend":"dolt","dolt_mode":"server","dolt_server_user":"root","dolt_server_host":"beads.example","dolt_database":"infra"}`,
			admitted: true,
		},
		{
			name:     "no dolt_mode and a host elsewhere infers server mode",
			config:   `{"backend":"dolt","dolt_server_host":"beads.example","dolt_database":"infra"}`,
			admitted: true,
		},
		{
			name:     "dolt_mode spelled in capitals is still server mode",
			config:   `{"backend":"dolt","dolt_mode":"Server","dolt_server_host":"beads.example"}`,
			admitted: true,
		},
		{
			name:      "dolt_mode with a trailing space selects embedded storage",
			config:    `{"backend":"dolt","dolt_mode":"server ","dolt_server_host":"beads.example"}`,
			wantInMsg: `(dolt_mode "server ", dolt_server_host "beads.example") selects embedded mode`,
		},
		{
			name:      "no dolt_mode and a host on this machine is embedded",
			config:    `{"backend":"dolt","dolt_server_host":"127.0.0.1"}`,
			wantInMsg: "selects embedded mode",
		},
		{
			name:      "a backend spelled other than the library's dolt",
			config:    `{"backend":" dolt","dolt_mode":"server"}`,
			wantInMsg: `names the " dolt" backend`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city, provider, spec := hostedCityWithProvider(t)
			workspaceWithConfig(t, city, tc.config)
			classes, err := workspaceClasses()
			if err != nil {
				t.Fatalf("building the served class set: %v", err)
			}
			if !tc.admitted {
				forbidLibraryOpens(t)
				stubWorkspaceGateVersionOnly(t, "bd version "+beadstest.LinkedSeriesBDVersion())
				store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
				assertBackendRefusal(t, store, closer, err, tc.wantInMsg)
				return
			}
			reached := errors.New("the credential-bridge open was reached")
			opened := stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return reached })
			_, _, err = engineOpener(t, provider).OpenEngine(spec, classes)
			if !*opened || !errors.Is(err, reached) {
				t.Fatalf("OpenEngine: opened=%v err=%v, want the gateway open reached", *opened, err)
			}
		})
	}
}

// stubWorkspaceGateVersionOnly stubs the PATH bd version reader alone.
func stubWorkspaceGateVersionOnly(t *testing.T, line string) {
	t.Helper()
	orig := workspaceBDVersion
	workspaceBDVersion = func() (string, error) { return line, nil }
	t.Cleanup(func() { workspaceBDVersion = orig })
}

// The library's host rule, address by address (configfile.IsLocalHostString):
// only this machine's own spellings infer nothing.
func TestLibraryLocalHostMatchesTheLibrarysRule(t *testing.T) {
	for _, tc := range []struct {
		host  string
		local bool
	}{
		{host: "", local: true},
		{host: "localhost", local: true},
		{host: "LOCALHOST", local: true},
		{host: "\t127.0.0.1\t", local: true},
		{host: "0.0.0.0", local: true},
		{host: "::1", local: true},
		{host: "[::1]", local: true},
		{host: "::", local: true},
		{host: "::ffff:127.0.0.1", local: true},
		{host: "127.0.0.2", local: false},
		{host: "10.0.0.5", local: false},
		{host: "fe80::1%lo0", local: false},
		{host: "beads.example", local: false},
	} {
		if got := libraryLocalHost(tc.host); got != tc.local {
			t.Errorf("libraryLocalHost(%q) = %v, want %v", tc.host, got, tc.local)
		}
	}
}

// Round-2 finding 4: the record's sequence, a workspace with `{}` metadata and
// valid classes under BD_IGNORE_SCHEMA_SKEW=1, and its siblings. Each meets
// the refusal it met before the backend gate existed, paired on the original
// (embedded) workspace fixture and the hosted one, and the library is opened
// in none of them.
func TestOpenEngineKeepsTheExistingRefusalsAheadOfTheBackendGate(t *testing.T) {
	fixtures := []struct {
		name   string
		config string
		city   func(*testing.T) (string, storebinding.Provider, storebinding.BindingSpec)
	}{
		{name: "embedded workspace", config: "{}\n", city: cityWithProvider},
		{name: "hosted gateway workspace", config: hostedGatewayMetadata, city: hostedCityWithProvider},
	}
	cases := []struct {
		name    string
		env     map[string]string
		bd      func() (string, error)
		schema  bool
		consent bool
		want    string
	}{
		{name: "BD_IGNORE_SCHEMA_SKEW is set", env: map[string]string{beads.BDIgnoreSchemaSkewEnv: "1"}, schema: true, want: beads.BDIgnoreSchemaSkewEnv},
		{name: "bd is a newer series", bd: func() (string, error) { return "bd version " + beadstest.NewerSeriesBDVersion(), nil }, schema: true, want: "a newer release series"},
		{name: "bd is an older series", bd: func() (string, error) { return "bd version " + beadstest.OlderSeriesBDVersion(), nil }, schema: true, want: "an older release series"},
		{name: "bd version is unrecognized", bd: func() (string, error) { return "bd version dev", nil }, schema: true, want: "cannot be confirmed"},
		{name: "bd version fails", bd: func() (string, error) { return "", errors.New("exit status 126") }, schema: true, want: "could not report its version"},
		{name: "BD_ALLOW_MIGRATE is set", env: map[string]string{"BD_ALLOW_MIGRATE": "1"}, consent: true, want: "BD_ALLOW_MIGRATE"},
		{name: "BD_ALLOW_REMOTE_MIGRATE is set", env: map[string]string{"BD_ALLOW_REMOTE_MIGRATE": "true"}, consent: true, want: "BD_ALLOW_REMOTE_MIGRATE"},
	}
	for _, fixture := range fixtures {
		for _, tc := range cases {
			t.Run(fixture.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
				t.Setenv("BD_ALLOW_MIGRATE", "")
				t.Setenv("BD_ALLOW_REMOTE_MIGRATE", "")
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				bd := tc.bd
				if bd == nil {
					bd = func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }
				}
				stubWorkspaceGate(t, bd, func() error { return nil })
				forbidLibraryOpens(t)
				city, provider, spec := fixture.city(t)
				workspaceWithConfig(t, city, fixture.config)
				classes, err := workspaceClasses()
				if err != nil {
					t.Fatalf("building the served class set: %v", err)
				}
				store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
				if store != nil || closer != nil {
					t.Fatal("a refused workspace returned a store or closer")
				}
				if errors.Is(err, ErrWorkspaceBackendRefused) {
					t.Fatalf("OpenEngine = %v; the backend gate hid the existing refusal", err)
				}
				switch {
				case tc.schema:
					assertWorkspaceSchemaRefusal(t, err, tc.want)
				case tc.consent:
					if !errors.Is(err, beads.ErrNativeOpenMigrateConsent) || !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("OpenEngine = %v, want %v naming %s", err, beads.ErrNativeOpenMigrateConsent, tc.want)
					}
				}
			})
		}
	}
}

// Round-2 finding 3: the city runs a bd its BD_BIN pin (or workspace PATH)
// names, and the process PATH carries another. The binding's series check
// judges the bd the factory's reader names, the reader the city's commands and
// its stand-down monitor use, in both directions: a compatible pinned bd is
// admitted beside an older one first on PATH, and an older pinned bd is
// refused beside a compatible one on PATH.
func TestOpenEngineJudgesTheBdTheCityRuns(t *testing.T) {
	linked := "bd version " + beadstest.LinkedSeriesBDVersion()
	older := "bd version " + beadstest.OlderSeriesBDVersion()
	for _, tc := range []struct {
		name         string
		city, onPATH string
		admitted     bool
	}{
		{name: "pinned bd compatible, older bd first on PATH", city: linked, onPATH: older, admitted: true},
		{name: "pinned bd older, compatible bd first on PATH", city: older, onPATH: linked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
			reached := errors.New("the credential-bridge open was reached")
			opened := stubWorkspaceGate(t, func() (string, error) { return tc.onPATH, nil }, func() error { return reached })
			city := t.TempDir()
			spec := storebinding.BindingSpec{
				Name: "infra", Provider: ProviderID, ConfigRef: testConfigRef, CityRoot: city,
				URL: "https://beads.example/workspaces/infra", Auth: storebinding.AuthCredentialProvider,
			}
			var readFor []string
			provider, err := ProviderFactory{BDVersion: func(cityRoot string) (string, error) {
				readFor = append(readFor, cityRoot)
				return tc.city, nil
			}}.New(spec)
			if err != nil {
				t.Fatalf("constructing the provider: %v", err)
			}
			provisionHostedWorkspace(t, city)
			classes, err := workspaceClasses()
			if err != nil {
				t.Fatalf("building the served class set: %v", err)
			}
			_, _, err = engineOpener(t, provider).OpenEngine(spec, classes)
			if len(readFor) != 1 || readFor[0] != city {
				t.Fatalf("the city's bd reader was called for %q, want once for %q", readFor, city)
			}
			if tc.admitted {
				if !*opened || !errors.Is(err, reached) {
					t.Fatalf("OpenEngine: opened=%v err=%v, want the gateway open reached", *opened, err)
				}
				return
			}
			if *opened {
				t.Fatal("the library was opened beside the city's older-series bd")
			}
			assertWorkspaceSchemaRefusal(t, err, "the bd this city runs is bd "+strings.TrimSuffix(beadstest.OlderSeriesBDVersion(), ".0")+".x, an older release series")
		})
	}
}

// Round-2 finding 7 on the workspace path: a gateway opens a store behind the
// library without migrating it, and the post-open read refuses it; the
// refusal names it behind, not ahead.
func TestOpenWorkspaceNamesAStoreBehindTheLibraryAsBehind(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	city, provider, spec := hostedCityWithProvider(t)
	provisionHostedWorkspace(t, city)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	p, ok := provider.(*workspaceProvider)
	if !ok {
		t.Fatalf("provider is %T, want *workspaceProvider", provider)
	}
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	aheadMain, _ := beadstest.AheadSchemaCursors()
	for _, tc := range []struct {
		name          string
		main, ignored int
		want          string
	}{
		{name: "ignored lane behind (pulled main)", main: libraryMain, ignored: libraryIgnored - 5, want: "this workspace's store is behind it"},
		{name: "main lane behind", main: libraryMain - 5, ignored: libraryIgnored, want: "this workspace's store is behind it"},
		{name: "one lane ahead, the other behind", main: aheadMain, ignored: libraryIgnored - 5, want: "this workspace's store is ahead of it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHostedOpen(t, func(scope string, opts ...beads.NativeDoltStoreOption) *beads.NativeDoltStore {
				return beads.NewNativeDoltStoreForScopeForTest(scope, newWorkspaceCursorStorage(t, int64(tc.main), int64(tc.ignored)), opts...)
			})
			engine, err := p.openWorkspace(spec, classes)
			if engine != nil {
				t.Fatal("a refused open returned an engine")
			}
			assertWorkspaceSchemaRefusal(t, err, tc.want, fmt.Sprintf("its schema cursors read main v%d, ignored v%d", tc.main, tc.ignored))
		})
	}
}

// Round-2 finding 8: the refusal's way out names only providers this binary
// registers, and the served-binding note that holds re-pointing.
func TestWorkspaceRefusalAdviceNamesASupportedRecovery(t *testing.T) {
	for _, want := range []string{"keep running the previous gc", "sqlite-beads", "served-binding note", "docs/runbooks/split-storage-classes.md"} {
		if !strings.Contains(workspaceRecoveryAdvice, want) {
			t.Errorf("workspaceRecoveryAdvice %q does not name %q", workspaceRecoveryAdvice, want)
		}
	}
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	forbidLibraryOpens(t)
	stubWorkspaceGateVersionOnly(t, "bd version "+beadstest.LinkedSeriesBDVersion())
	city, provider, spec := cityWithProvider(t)
	workspaceWithConfig(t, city, "{}\n")
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	_, _, err = engineOpener(t, provider).OpenEngine(spec, classes)
	if err == nil {
		t.Fatal("an embedded workspace was admitted")
	}
	assertNoUnavailableProviderAdvice(t, err)
}
