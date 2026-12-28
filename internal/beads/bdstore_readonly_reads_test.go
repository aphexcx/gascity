package beads

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTestMetadata(t *testing.T, scope, metadata string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(scope, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, ".beads", "metadata.json"), []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBdStoreGetUsesReadonlyWhenNonProxied(t *testing.T) {
	cases := []struct {
		name         string
		metadata     string // empty writes no metadata.json
		wantReadOnly bool
	}{
		{
			name:         "server dolt uses readonly",
			metadata:     `{"backend":"dolt","dolt_mode":"server","dolt_database":"hq"}`,
			wantReadOnly: true,
		},
		{
			name:         "embedded dolt uses readonly",
			metadata:     `{"backend":"dolt","dolt_mode":"embedded","dolt_database":"hq"}`,
			wantReadOnly: true,
		},
		{
			name:         "dolt without explicit mode uses readonly",
			metadata:     `{"backend":"dolt"}`,
			wantReadOnly: true,
		},
		{
			name:         "proxied-server omits readonly",
			metadata:     `{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"gc"}`,
			wantReadOnly: false,
		},
		{
			name:         "proxied-server without backend omits readonly",
			metadata:     `{"dolt_mode":"proxied-server"}`,
			wantReadOnly: false,
		},
		{
			name:         "doltlite uses readonly even with proxied-server mode",
			metadata:     `{"backend":"doltlite","dolt_mode":"proxied-server"}`,
			wantReadOnly: true,
		},
		{
			name:         "missing metadata omits readonly",
			metadata:     "",
			wantReadOnly: false,
		},
		{
			name:         "corrupt metadata omits readonly",
			metadata:     "{not json",
			wantReadOnly: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scope := t.TempDir()
			if tc.metadata != "" {
				writeTestMetadata(t, scope, tc.metadata)
			}
			var gotShowArgs []string
			store := NewBdStore(scope, func(_, name string, args ...string) ([]byte, error) {
				if name != "bd" {
					t.Fatalf("runner name = %q, want bd", name)
				}
				gotShowArgs = append([]string(nil), args...)
				return []byte(`[{"id":"hq-1","title":"ok","status":"open","issue_type":"task","created_at":"2026-12-23T00:00:00Z"}]`), nil
			})

			b, err := store.Get("hq-1")
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if b.ID != "hq-1" {
				t.Fatalf("Get ID = %q, want hq-1", b.ID)
			}

			want := []string{"show", "--json", "hq-1"}
			if tc.wantReadOnly {
				want = []string{"--readonly", "show", "--json", "hq-1"}
			}
			if !slices.Equal(gotShowArgs, want) {
				t.Fatalf("Get ran %q, want %q", gotShowArgs, want)
			}
		})
	}
}

func TestBdStoreGetWispFallbackAndEphemeralListUseReadonlyWhenNonProxied(t *testing.T) {
	for _, tc := range []struct {
		name         string
		metadata     string
		wantReadOnly bool
	}{
		{
			name:         "server dolt uses readonly",
			metadata:     `{"backend":"dolt","dolt_mode":"server","dolt_database":"hq"}`,
			wantReadOnly: true,
		},
		{
			name:         "proxied-server omits readonly",
			metadata:     `{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"gc"}`,
			wantReadOnly: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := t.TempDir()
			writeTestMetadata(t, scope, tc.metadata)

			var calls [][]string
			store := NewBdStore(scope, func(_, _ string, args ...string) ([]byte, error) {
				calls = append(calls, append([]string(nil), args...))
				verb := args[0]
				if verb == "--readonly" && len(args) > 1 {
					verb = args[1]
				}
				switch verb {
				case "show":
					return nil, errors.New("exit status 1: Issue hq-wisp-1 not found")
				case "query":
					return []byte(`[{"id":"hq-wisp-1","title":"wisp","status":"open","issue_type":"task","labels":["gc:session"],"created_at":"2026-12-23T00:00:00Z","ephemeral":true}]`), nil
				case "list":
					return []byte(`[]`), nil
				default:
					t.Fatalf("unexpected bd command: %q", args)
					return nil, nil
				}
			})

			// 1. Get falling back to wisp-tier by-ID query.
			b, err := store.Get("hq-wisp-1")
			if err != nil {
				t.Fatalf("Get(wisp): %v", err)
			}
			if b.ID != "hq-wisp-1" || !b.Ephemeral {
				t.Fatalf("Get(wisp) = %+v, want ephemeral hq-wisp-1", b)
			}
			if len(calls) != 2 {
				t.Fatalf("Get(wisp) calls = %q, want 2 (show + query)", calls)
			}
			wantShow := []string{"show", "--json", "hq-wisp-1"}
			wantByID := []string{"query", "--json", "ephemeral=true AND id=hq-wisp-1", "--all", "--limit", "1"}
			if tc.wantReadOnly {
				wantShow = append([]string{"--readonly"}, wantShow...)
				wantByID = append([]string{"--readonly"}, wantByID...)
			}
			if !slices.Equal(calls[0], wantShow) {
				t.Fatalf("show args = %q, want %q", calls[0], wantShow)
			}
			if !slices.Equal(calls[1], wantByID) {
				t.Fatalf("wisp by-id query args = %q, want %q", calls[1], wantByID)
			}

			// 2. listEphemeral via List(TierWisps).
			calls = nil
			wisps, err := store.List(ListQuery{Label: "gc:session", TierMode: TierWisps})
			if err != nil {
				t.Fatalf("List(TierWisps): %v", err)
			}
			if len(wisps) != 1 || wisps[0].ID != "hq-wisp-1" {
				t.Fatalf("List(TierWisps) = %+v, want [hq-wisp-1]", wisps)
			}
			var queryArgs []string
			for _, c := range calls {
				if slices.Contains(c, "query") {
					queryArgs = c
				}
			}
			if len(queryArgs) == 0 {
				t.Fatalf("no bd query call recorded in %q", calls)
			}
			gotRO := queryArgs[0] == "--readonly"
			if gotRO != tc.wantReadOnly {
				t.Fatalf("listEphemeral query args = %q, want readonly=%v", queryArgs, tc.wantReadOnly)
			}
			if tc.wantReadOnly && (len(queryArgs) < 2 || queryArgs[1] != "query") {
				t.Fatalf("listEphemeral readonly query args = %q, want [--readonly query ...]", queryArgs)
			}
		})
	}
}

// TestBdStoreStrictReadOnlyList is a list that must start no upkeep of bd's: each
// bd command it takes runs with --readonly. A store that is not known to have
// that mode gets no command at all.
func TestBdStoreStrictReadOnlyList(t *testing.T) {
	const (
		loops     = "list --json --type=convergence --include-infra --include-gates --include-templates --limit 0"
		ephemeral = "query --json ephemeral=true AND type=convergence --limit 0"
	)
	queries := []struct {
		name  string
		query ListQuery
		want  []string
	}{
		{"both tiers", ListQuery{Type: "convergence", TierMode: TierBoth}, []string{loops, ephemeral}},
		{"ephemeral tier", ListQuery{Type: "convergence", TierMode: TierWisps}, []string{loops, ephemeral}},
		{"main tier", ListQuery{Type: "convergence"}, []string{"list --json --type=convergence --include-infra --include-gates --limit 0"}},
		{"by id", ListQuery{IDs: []string{"hq-1"}, IncludeClosed: true, TierMode: TierBoth}, []string{
			"list --json --all --include-infra --include-gates --include-templates --limit 0 --id hq-1",
		}},
	}
	for _, scope := range []struct {
		name     string
		metadata string // empty writes no metadata.json
		strict   bool
	}{
		{"server", `{"backend":"dolt","dolt_mode":"server"}`, true},
		{"embedded", `{"backend":"dolt","dolt_mode":"embedded"}`, true},
		{"proxied-server", `{"backend":"dolt","dolt_mode":"proxied-server"}`, false},
		{"no metadata", "", false},
	} {
		for _, tc := range queries {
			t.Run(scope.name+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if scope.metadata != "" {
					writeTestMetadata(t, dir, scope.metadata)
				}
				var calls []string
				store := NewBdStore(dir, func(_, _ string, args ...string) ([]byte, error) {
					calls = append(calls, strings.Join(args, " "))
					return []byte("[]"), nil
				})
				tc.query.StrictReadOnly = true
				_, err := store.List(tc.query)
				var want []string
				if scope.strict {
					for _, call := range tc.want {
						want = append(want, "--readonly "+call)
					}
				}
				if errors.Is(err, ErrStrictReadOnlyUnsupported) == scope.strict || (scope.strict && err != nil) {
					t.Errorf("List = %v, want a refusal: %t", err, !scope.strict)
				}
				if !slices.Equal(calls, want) {
					t.Errorf("bd ran %q, want %q", calls, want)
				}
			})
		}
	}
}

func TestBDCommandTimeoutForLeadingReadonlyFlag(t *testing.T) {
	if got := bdCommandTimeoutFor("bd", []string{"--readonly", "query", "--json", "ephemeral=true", "--limit", "1"}); got != bdQueryCommandTimeout {
		t.Fatalf("bd --readonly query timeout = %s, want %s", got, bdQueryCommandTimeout)
	}
	if got := bdCommandTimeoutFor("bd", []string{"--readonly", "show", "--json", "hq-1"}); got != bdReadCommandTimeout {
		t.Fatalf("bd --readonly show timeout = %s, want %s", got, bdReadCommandTimeout)
	}
	if got := bdCommandTimeoutFor("bd", []string{"--readonly", "list", "--json"}); got != bdReadCommandTimeout {
		t.Fatalf("bd --readonly list timeout = %s, want %s", got, bdReadCommandTimeout)
	}
	// Ensure string formatting still recognizes non-readonly paths.
	if got := bdCommandTimeoutFor("bd", []string{"--dolt-auto-commit", "off", "create", "--graph", "/tmp/g.json", "--json"}); got != bdGraphApplyCommandTimeout {
		t.Fatalf("bd --dolt-auto-commit off create --graph timeout = %s, want %s", got, bdGraphApplyCommandTimeout)
	}
	if strings.TrimSpace(bdQueryCommandTimeout.String()) == "" {
		t.Fatal("empty timeout")
	}
}
