package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/cacheexec"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/spf13/cobra"
)

// bdSilentFallbackExitCode is the exit code gc bd emits when it detects
// that bd silently fell back to on-disk auto-import mode (managed Dolt
// unreachable). Distinct from bd's own exits so operators and CI can
// tell the loud-fail apart from a real bd error. Covers both the
// bd update path (gastownhall/gascity#2080) and the bd close path
// (gastownhall/gascity#2079) because both subcommands flow through doBd.
const bdSilentFallbackExitCode = 4

const bdSilentFallbackUserMessage = "gc bd: managed Dolt unreachable; bd fell back to on-disk auto-import mode. If this command wrote data, that write was NOT persisted. Restart the managed Dolt server (or check connectivity) and retry. (See gastownhall/gascity#2080.)"

// bdDoltStartConflictUserMessage is appended (bd's own output is left
// intact) when bd's error output suggests running `bd dolt start` to
// recover from an unreachable managed Dolt server. That command starts a
// second, unmanaged Dolt server that conflicts with gc's own managed server
// on the same data directory, so gc bd points at the gc-managed remedy
// instead. See gastownhall/gascity#1374.
const bdDoltStartConflictUserMessage = "gc bd: bd suggested \"bd dolt start\" to recover, but that starts a second, unmanaged Dolt server that will conflict with gc's managed server on the same data directory. Run \"gc start\" (or \"gc dolt restart\") to restart the managed Dolt server instead, then retry. (See gastownhall/gascity#1374.)"

// bdStderrScanLimit caps how much of bd's stderr gc retains to scan for the
// silent-fallback marker. bd emits the marker pair while opening the store —
// before it runs the subcommand — so the marker, when present, always lands
// within the first chunk of stderr. Capping the retained prefix keeps memory
// bounded for bd subcommands that stream large stderr output.
const bdStderrScanLimit = 64 << 10 // 64 KiB

// headLimitedWriter retains only the first limit bytes written to it and
// discards the rest, so scanning bd's stderr for the silent-fallback marker
// never holds an unbounded copy of the stream. It always reports a full
// write so it is safe as an io.MultiWriter sink.
type headLimitedWriter struct {
	buf   []byte
	limit int
}

func (w *headLimitedWriter) Write(p []byte) (int, error) {
	if room := w.limit - len(w.buf); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		w.buf = append(w.buf, p[:room]...)
	}
	return len(p), nil
}

func (w *headLimitedWriter) String() string { return string(w.buf) }

func newBdCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bd [bd-args...]",
		Short: "Run bd in the correct rig directory",
		Long: `Run a bd command routed to the correct rig directory.

When beads belong to a rig (not the city root), bd must run from the
rig directory to find the correct .beads database. This command resolves
the rig automatically from the --rig flag or by detecting the bead prefix
in the arguments.

Use --rig <name> to pin a specific rig store, or --city <path> to pin the
city (HQ) store. An explicit --city is a true scope override: it forces the
city store and disables rig auto-detection (GC_RIG, cwd, bead prefix), so a
deliberate city-scoped query is never silently downgraded to a rig store.

On a city that serves a coordination class from its own [storage] binding,
a by-id read or write of a bead that binding owns is answered in process
from the binding, not by bd against a work store that does not hold it.
--rig is refused for those beads rather than ignored or honored: it names a
work scope, and a relocated class is not partitioned by rig, so there is
nothing to narrow within. Drop --rig for a class-owned id. Auto-detected
scope (GC_RIG, -C, cwd) is unaffected, and --city still selects which city's
binding answers.

"gc bd ready" is refused outright on such a city, whatever arguments it is
given, and so is "gc bd list --ready", which bd documents as the same
semantics: both compute a frontier over one ledger and take no selector that
could reach another, so the answer is the work-class subset of the city's
ready set with no way to tell. Use "gc ready", which federates every store
the city spreads work across. It is flag-compatible with the "bd ready"
invocation the generated work query builds, not with all of "bd ready" —
"gc ready --help" lists what it takes. A city that relocates no class is
unaffected.

For create and update, relative --body-file and --design-file paths are
resolved from the caller's working directory before selecting the rig.
The stdin marker "-" is preserved. --acceptance takes literal text, not a
file path, as in bd.

A "list" that filters on the wisps (ephemeral) tier —
"--type=molecule", "--type=wisp", "--mol-type", "--wisp-type" — also gets
"--include-infra". bd skips that tier on any list without the flag, so those
filters would otherwise return [] and exit 0 on a ledger full of live
molecules. Every other list is forwarded as written. "heartbeat
<issue-id>" forwards to bd's native heartbeat, which refreshes the claim's
lease and fails loudly when the caller no longer owns it. "show <id>
--watch" (or "show --current --watch", or the "view" alias) on a scope that
uses bd's proxied-server transport (the default for a new city), where bd
refuses watch mode, is served by gc instead: it re-runs "bd show" every 2
seconds and redraws when the bead's status or update time changes, until
Ctrl+C. Like bd's own watch, it renders the plain form and ignores show's
display flags (--json, --short, --long, --refs, --children). gc adds one
subcommand of its own: "release-if-current <issue-id> <assignee>", which
conditionally resets an in-progress assignment only when the bead still has
that assignee.

On a city whose city.toml sets [federation] identity = "<name>", every
bead "gc bd create" makes (in the city scope and every rig scope) is
labeled owner:<name>, so every bead this city creates in a bead store it
shares with other cities names the city that owns it; each federated
city's claim path refuses beads owned by another city. An owner: label
you pass yourself, or one bd copies from the bead's --parent, is kept as
given (a child stays in its parent's lane), and the gc-only
--no-owner-label flag (stripped before dispatch) leaves one create
unlabeled. The label travels IN the create, so bd never publishes the
bead unowned: a single create gets --labels=owner:<name> added right
after the verb (a child of a --parent owned by another city gets that
parent's owner, read first; a parent that cannot be read refuses the
create); a --graph plan or a --file batch is rewritten into a temporary
copy with the owner on every node or issue (per-row labels, which bd
persists in the create's own transaction) and bd is pointed at the copy.
The bead bd reports created is then read back, and only a bead that came
out unowned is labeled afterwards. A create whose output names no bead is
said out loud on stderr. With the identity unset, create is untouched.

Closing your own claim uses its recorded assignee as the bd actor when it
matches GC_SESSION_ID. Unaliased sessions claim under this durable session
ID; a runtime session name may be reused by a later pool occupant. Claims
already held by the effective BEADS_ACTOR keep that actor. Another session's
claim keeps bd's normal refusal. An explicit --actor is honored and its
value does not select the bead store.

A work bead records gc.work_outcome before closing: shipped, ran, no-op,
blocked, or abandoned. For shipped code, set gc.work_commit to the commit
and gc.work_branch to a branch containing it. For a non-git deliverable,
set gc.work_commit to its absolute artifact path (starting with /); no
branch is required and git reachability is not checked. The path records
the deliverable; the gate does not check whether it exists on this host.
Use ran for a completed operational run that intentionally produces no
code or artifact, and describe its result in --reason. Use no-op when no
work was needed. Keep gc.outcome=pass|fail as the separate run/step result.
The work-record gate warns by default; GC_WORK_RECORD_ENFORCE=1 blocks
invalid records. It also validates atomic update --status=closed calls.

gc bd forces BD_EXPORT_AUTO=false to prevent bd's git auto-export hook
from wedging the wrapper after printing command output. If you need
auto-export behavior, invoke bd directly.`,
		Example: `  gc bd --rig my-project list
  gc bd --rig my-project create "New task"
  gc bd show my-project-abc          # auto-detects rig from bead prefix
  gc bd list --rig my-project -s open
  gc bd --city /path/to/city list    # pins the city (HQ) store, no rig auto-detect
  gc bd heartbeat my-project-abc     # refresh the claim lease you hold
  gc bd release-if-current my-project-abc worker-1
  gc bd update my-project-abc --set-metadata 'gc.work_outcome=ran'
  gc bd close my-project-abc --reason 'Completed the operational sweep'
  gc bd update my-project-abc --set-metadata 'gc.work_outcome=shipped' --set-metadata 'gc.work_commit=/city/reports/result.txt'
  gc bd create "title" --no-owner-label   # skip the owner:<identity> stamp on a federated city`,
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error {
			// Plumb doBd's numeric exit code through exitForCode so the
			// process exit code matches the documented contract above
			// (bdSilentFallbackExitCode = 4) and bd's own exit codes are
			// preserved. Returning errExit on any non-zero would collapse
			// every code to 1 and defeat the operator/CI signal the loud-
			// fail was meant to provide.
			return exitForCode(doBd(args, stdout, stderr))
		},
	}
	return cmd
}

// bdBeadExists reports whether a bead ID resolves in a candidate store. It is
// called only to decide which store a bd invocation is scoped to, so it takes
// the city config the caller already loaded: without it, every candidate probe
// re-loaded the whole city config inside the store open.
var bdBeadExists = func(cityPath string, cfg *config.City, target execStoreTarget, beadID string) bool {
	store, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
	if err != nil {
		return false
	}
	bead, err := store.Get(beadID)
	return err == nil && strings.TrimSpace(bead.ID) != ""
}

func bdCommandEnv(cityPath string, cfg *config.City, target execStoreTarget) ([]string, error) {
	return bdCommandEnvWithOptions(cityPath, cfg, target, bdEnvOptions{recovery: bdRecoveryWithProvider})
}

// Only help and version invocations are known to run without a store.
func bdPassthroughRecovery(args []string) bdRecoveryLevel {
	if i, hidden := bdVerbIndexAfterGlobals(args); !hidden && i >= 0 && (args[i] == "version" || args[i] == "help") {
		return bdRecoveryFromState
	}
	if len(args) == 0 {
		return bdRecoveryWithProvider
	}
	for _, arg := range args {
		if arg != "--version" && arg != "--help" && arg != "-h" {
			return bdRecoveryWithProvider
		}
	}
	return bdRecoveryFromState
}

func bdCommandEnvWithOptions(cityPath string, cfg *config.City, target execStoreTarget, opts bdEnvOptions) ([]string, error) {
	var overrides map[string]string
	var err error
	if target.ScopeKind == "rig" {
		overrides, err = opts.rigEnv(context.Background(), cityPath, cfg, target.ScopeRoot)
	} else {
		overrides, err = opts.cityEnv(context.Background(), cityPath)
	}
	if err != nil {
		return nil, err
	}
	if target.ScopeKind != "rig" {
		overrides["GC_RIG"] = ""
		overrides["GC_RIG_ROOT"] = ""
		overrides["BEADS_DIR"] = filepath.Join(target.ScopeRoot, ".beads")
	}
	overrides["GC_STORE_ROOT"] = target.ScopeRoot
	overrides["GC_STORE_SCOPE"] = target.ScopeKind
	overrides["GC_BEADS_PREFIX"] = target.Prefix
	applyExportSuppressionEnv(overrides)
	// bd may invoke gc again through its provider/lifecycle hooks. Pin those
	// recursive calls to this exact executable rather than inheriting an
	// ambient GC_BIN or resolving an unrelated gc from PATH.
	executable, err := resolveBdInvokingGCBinary()
	if err != nil {
		return nil, err
	}
	overrides["GC_BIN"] = executable
	return mergeRuntimeEnv(os.Environ(), overrides), nil
}

func resolveBdInvokingGCBinary() (string, error) {
	executable, err := resolveInvokingExecutable()
	if err != nil {
		return "", fmt.Errorf("resolve invoking gc executable: %w", err)
	}
	if !filepath.IsAbs(executable) {
		return "", fmt.Errorf("invoking gc executable %q is not absolute", executable)
	}
	canonical, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("canonicalize invoking gc executable: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("stat invoking gc executable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("invoking gc executable %q is not an executable regular file", canonical)
	}
	return canonical, nil
}

// pinBdGCEnvironment replaces ambient GC_BIN with the physical invoking
// executable before the beads runner merges the child environment.
func pinBdGCEnvironment(env map[string]string) error {
	gcBin, err := resolveBdInvokingGCBinary()
	if err != nil {
		return err
	}
	env["GC_BIN"] = gcBin
	return nil
}

// bestEffortBdGCBinaryWarning fires once per process.
var bestEffortBdGCBinaryWarning sync.Once

// pinBdGCEnvironmentBestEffort is pinBdGCEnvironment for the legacy managed
// path, where main never set GC_BIN for gc's own bd invocations at all.
//
// The strict resolver refuses when the physical path behind os.Executable() is
// gone — a Homebrew/Nix upgrade that removed the old store or Cellar directory a
// still-running supervisor resolved through. Making that refusal fatal for every
// bd runner turned an upgrade into a supervisor whose session reconciler, store
// opens, health, recover and its own SIGTERM shutdown all fail until restart,
// leaving the managed Dolt unstopped. Where GC_BIN is load-bearing — the bd
// store bridge's hook callbacks, and provider-owned scopes where bd re-invokes
// gc — the refusal stays; here the pin degrades to main's own fallback chain and
// says so once.
func pinBdGCEnvironmentBestEffort(env map[string]string) {
	if env == nil {
		return
	}
	gcBin, err := resolveBdInvokingGCBinary()
	if err == nil {
		env["GC_BIN"] = gcBin
		return
	}
	bestEffortBdGCBinaryWarning.Do(func() {
		log.Printf("gc: cannot canonicalize the invoking gc executable (%v); bd callbacks will use the ambient GC_BIN or PATH gc until this process restarts", err)
	})
	if fallback := bestEffortInvokingGCBinary(); fallback != "" {
		env["GC_BIN"] = fallback
	}
}

// bestEffortInvokingGCBinary reproduces the fallback chain this branch replaced:
// the absolute path os.Executable() reports, then a gc on PATH, then nothing at
// all — in which case the caller leaves whatever GC_BIN the environment already
// carries.
//
// Each link has to name a binary that still runs. gc-beads-bd.sh treats any
// non-empty GC_BIN as authoritative (resolve_gc_helper_bin) and `die`s when the
// exec fails, so handing it the removed path the strict resolver just rejected
// turns a recover that would have completed through the script's shell-native
// fallbacks into one that SIGTERMs the managed Dolt and exits before restarting
// it. An empty GC_BIN is the better answer than a dead one.
func bestEffortInvokingGCBinary() string {
	if executable, err := resolveInvokingExecutable(); err == nil && filepath.IsAbs(executable) && runnableGCBinary(executable) {
		return executable
	}
	if found, err := exec.LookPath("gc"); err == nil && runnableGCBinary(found) {
		return found
	}
	return ""
}

// runnableGCBinary reports whether path still names an executable file. Stat
// follows symlinks, so a link whose target an upgrade removed is refused too.
func runnableGCBinary(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func warnExternalBdOverrideDrift(stderr io.Writer, cityPath string, target execStoreTarget) {
	resolved, ok, err := canonicalScopeDoltTarget(cityPath, target.ScopeRoot)
	if err != nil || !ok || !resolved.External {
		return
	}
	var drift []string
	if host := strings.TrimSpace(os.Getenv("GC_DOLT_HOST")); host != "" && host != strings.TrimSpace(resolved.Host) {
		drift = append(drift, fmt.Sprintf("GC_DOLT_HOST=%s (canonical %s)", host, strings.TrimSpace(resolved.Host)))
	}
	if port := strings.TrimSpace(os.Getenv("GC_DOLT_PORT")); port != "" && port != strings.TrimSpace(resolved.Port) {
		drift = append(drift, fmt.Sprintf("GC_DOLT_PORT=%s (canonical %s)", port, strings.TrimSpace(resolved.Port)))
	}
	if len(drift) == 0 {
		return
	}
	_, _ = fmt.Fprintf(stderr, "gc bd: warning: ignoring ambient Dolt host/port override for external target: %s\n", strings.Join(drift, ", "))
}

// rewriteBdHeartbeatArgs validates the `heartbeat <issue-id>` subcommand and
// forwards it to bd's NATIVE heartbeat, which pushes the claim's
// lease_expires_at forward and fails loudly when the caller no longer owns
// the claim (reclaimed lease, closed issue). gc used to rewrite this into
// `update <issue-id> --set-metadata gc.last_heartbeat_at=<now>` — a write
// nothing reads — which reported success while leaving the lease untouched,
// so a worker's claim could go stale mid-task under a green heartbeat
// (dip-wdt5aq). The id is validated here so a malformed id never reaches
// bd's prefix-based rig auto-detection. Args that do not begin with
// "heartbeat" pass through unchanged.
func rewriteBdHeartbeatArgs(bdArgs []string) ([]string, error) {
	if len(bdArgs) == 0 || bdArgs[0] != "heartbeat" {
		return bdArgs, nil
	}
	rest := bdArgs[1:]
	// A bead id never contains whitespace; reject any (leading, trailing, or
	// internal) rather than forwarding a malformed id that would break bd's
	// prefix-based rig auto-detection. Also reject empty and flag-shaped args.
	if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") ||
		strings.IndexFunc(rest[0], unicode.IsSpace) >= 0 {
		return nil, fmt.Errorf("usage: gc bd heartbeat <issue-id>")
	}
	return []string{"heartbeat", rest[0]}, nil
}

// bdRigQualifiedMetadataRefusal refuses an outgoing lease owner or route target
// whose rig segment is absent from the loaded city configuration. These values
// are opaque to bd, so gc bd is the common admission boundary for stale and
// external writers.
//
// Actor names without a slash remain compatible: historic dotted identities
// are provenance, not rig-qualified routes. Both bd metadata spellings are
// examined so --metadata cannot bypass the --set-metadata guard. Inputs this
// preflight cannot interpret exactly are refused before bd can mutate state.
func bdRigQualifiedMetadataRefusal(cfg *config.City, bdArgs []string) (string, bool) {
	verb, args := bdflags.SplitGlobalFlags(bdArgs)
	// bd registers `new` as an alias for `create` (bd create --help: "Aliases:
	// create, new"), so the alias has to reach the same admission check AND the
	// same flag manifest. Normalizing here covers both, because those are the
	// only two things verb is read for. The gate alone would not: bdflags keys
	// its manifests under the canonical verb only and performs no alias
	// normalization, so ValueFlags("new") is nil, and an empty manifest steps
	// over no value — the failure mode globalValueFlags' doc comment calls
	// load-bearing.
	if verb == "new" {
		verb = "create"
	}
	if verb != "create" && verb != "update" {
		return "", false
	}
	valueFlags := bdflags.ValueFlags(verb)
	configuredRigs := make(map[string]struct{}, len(cfg.Rigs))
	for _, rig := range cfg.Rigs {
		configuredRigs[rig.Name] = struct{}{}
	}

	validate := func(key, value string) (string, bool) {
		if key != beadmeta.LeaseOwnerMetadataKey && key != beadmeta.RoutedToMetadataKey {
			return "", false
		}
		rig, _, qualified := strings.Cut(value, "/")
		if !qualified || rig == "" {
			return "", false
		}
		if _, ok := configuredRigs[rig]; ok {
			return "", false
		}
		return fmt.Sprintf("gc bd: refusing %s=%q: rig %q is not configured in this city\n", key, value, rig), true
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		value := ""
		switch {
		case arg == "--set-metadata" || arg == "--metadata":
			if i+1 >= len(args) {
				return fmt.Sprintf("gc bd: refusing %s without a value before write\n", arg), true
			}
			i++
			value = args[i]
		case strings.HasPrefix(arg, "--set-metadata="):
			value = strings.TrimPrefix(arg, "--set-metadata=")
		case strings.HasPrefix(arg, "--metadata="):
			value = strings.TrimPrefix(arg, "--metadata=")
		default:
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
			}
			continue
		}

		if strings.HasPrefix(arg, "--set-metadata") {
			key, metadataValue, ok := strings.Cut(value, "=")
			if !ok || strings.TrimSpace(key) == "" {
				return fmt.Sprintf("gc bd: refusing malformed --set-metadata value %q before write\n", value), true
			}
			if msg, refused := validate(key, metadataValue); refused {
				return msg, true
			}
			continue
		}

		metadataJSON := strings.TrimSpace(value)
		if strings.HasPrefix(metadataJSON, "@") {
			return fmt.Sprintf("gc bd: refusing --metadata %q: @file input cannot be validated before write\n", value), true
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
			return fmt.Sprintf("gc bd: refusing malformed --metadata value before write: %v\n", err), true
		}
		for key, rawValue := range metadata {
			if key != beadmeta.LeaseOwnerMetadataKey && key != beadmeta.RoutedToMetadataKey {
				continue
			}
			var metadataValue string
			if err := json.Unmarshal(rawValue, &metadataValue); err != nil {
				return fmt.Sprintf("gc bd: refusing non-string %s before write\n", key), true
			}
			if msg, refused := validate(key, metadataValue); refused {
				return msg, true
			}
		}
	}
	return "", false
}

func doBd(args []string, stdout, stderr io.Writer) int {
	cityName, rigName, bdArgs := extractBdScopeFlags(args)

	bdArgs, err := rewriteBdHeartbeatArgs(bdArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	bdArgs, err = absoluteBdDirectoryFlag(bdArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: resolving directory: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// Anchor caller-relative document paths before selecting the child cwd.
	bdArgs, err = absoluteBdInputFiles(bdArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: resolving input file: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// A `list` that filters on the wisps tier reaches that tier only with
	// --include-infra; without it bd answers [] and exit 0 on a ledger full of
	// molecules. See bd_wisp_tier.go.
	bdArgs = rewriteBdWispTierArgs(bdArgs)

	// Refuse a dropped --set-metadata pair before any store work, so nothing is
	// written and the exit code is honest. bd applies the subset and exits 0.
	if msg, mistyped := mistypedMetadataPairRefusal(bdArgs); mistyped {
		fmt.Fprint(stderr, msg) //nolint:errcheck // best-effort stderr
		return 1
	}

	cityPath, err := resolveBdCity(cityName)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// Use the full config load path (includes pack expansion + site
	// binding overlay) so migrated rigs (path only in .gc/site.toml)
	// resolve to their bound path. A raw config.Load here would make
	// every already-migrated rig look unbound and fail the new guard
	// in resolveBdScopeTarget / bdRigScopeTarget.
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: loading config: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if msg, refused := bdRigQualifiedMetadataRefusal(cfg, bdArgs); refused {
		fmt.Fprint(stderr, msg) //nolint:errcheck // best-effort stderr
		return 1
	}

	// On a federated city every bead this city creates names its owner
	// (internal/federation). The label travels IN the create — the argv for a
	// single create, the rewritten batch file for a --graph plan or a --file
	// batch (cmd_bd_owner_label.go, cmd_bd_owner_label_batch.go) — and the
	// bead bd reports created is read back afterwards, repaired only if it
	// came out unowned; the gc-owned opt-out is stripped first.
	owner, federated := cfg.Federation.OwnerLabel()
	var ownerOptOut bool
	bdArgs, ownerOptOut = stripBdNoOwnerLabel(bdArgs)
	stampOwner := false
	if federated && !ownerOptOut {
		switch bdCreateVerdict(bdArgs) {
		case bdVerbCreate:
			stampOwner = !bdHasBoolFlag(bdArgs, "--dry-run")
		case bdVerbHidden:
			if slices.Contains(bdArgs, "create") || slices.Contains(bdArgs, "new") {
				fmt.Fprintln(stderr, bdOwnerLabelHiddenVerbNotice) //nolint:errcheck // best-effort stderr
			}
		}
	}

	target, err := resolveBdScopeTarget(cfg, cityPath, rigName, bdArgs, cityName != "", stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	// `gc bd sql`, `gc bd query` and the selector verbs (`list`, `search`) are
	// passthroughs to bd, and bd answers about the bd ledger only. On a split
	// city a read that names a relocated class's beads comes back empty and exit
	// 0 — a confident wrong answer, and the one that reported live molecule roots
	// as missing. A frontier read (`gc bd ready`, or `gc bd list --ready`, which
	// runs the same query) is refused on the same seam for a different reason:
	// its whole result set is short by the relocated class whatever the argv.
	// Refuse both here, where the class routing is known; bd cannot know a class
	// was relocated.
	if msg, blind := bdSQLRelocatedClassRefusal(cfg, bdArgs); blind {
		if !bdRelocatedClassOverrideEnabled() {
			fmt.Fprintf(stderr, "gc bd: %s.%s\n", msg, bdRelocatedClassEscapeHint(bdRelocatedClassInvocationComputesFrontier(bdArgs))) //nolint:errcheck // best-effort stderr
			return 1
		}
		// Overridden, but never silently: the operator asked for a read this
		// ledger cannot answer by class, so the reason it would have been
		// refused travels with the result they are about to trust.
		fmt.Fprintf(stderr, "gc bd: %s is set; running anyway: %s\n", bdRelocatedClassOverrideEnvVar, msg) //nolint:errcheck // best-effort stderr
	}
	// The same split, on the write side. `gc bd create` is a passthrough too, and
	// bd writes the work ledger only, so a create whose SHAPE belongs to a
	// relocated class strands the bead in a ledger that class is never read from
	// — silently, because bd did what it was asked and exited 0. Placement is
	// impossible here (only argv crosses to the subprocess), so the create is
	// refused before anything is written and the refusal names the gc-native
	// command that mints it correctly.
	//
	// The read override above deliberately does not reach this arm: it exists
	// because the read scan classifies ambiguous TEXT and a refused read can be
	// re-run, while a stranded mint leaves a row under the wrong prefix that no
	// later read finds and no migration moves.
	//
	// It runs before the by-id door rather than after because the two answer
	// different questions and cannot shadow each other: this arm reads the
	// prospective bead's CLASS and never an addressed id, so a create that names
	// a relocated bead in --parent still reaches the ownership refusal, which
	// names that bead. When both are true the mint is what has to be stopped.
	if msg, stranded := bdRelocatedClassCreateRefusal(cfg, target.ScopeRoot, bdArgs); stranded {
		fmt.Fprintf(stderr, "gc bd: %s\n", msg) //nolint:errcheck // best-effort stderr
		return 1
	}
	// A by-ID operation whose subject a relocated class owns is answered in
	// process, from the binding that class is served from, and never handed to
	// the subprocess — which opens the work workspace and cannot see the bead.
	// It runs BEFORE the release-if-current arm below because that arm resolves
	// only the work scope: on a split city it would release against the ledger
	// the bead was moved off. See cmd_bd_by_id.go.
	//
	// rigName is the explicit --rig, and it travels because the WORK scope this
	// function just resolved and the class binding are two different ledgers: a
	// class-owned subject under an explicit --rig is refused rather than served
	// from a store the operator did not name. Auto-detected scope (GC_RIG, -C,
	// cwd) is resolved inside resolveBdScopeTarget and deliberately does not
	// travel — see refuseRigScopedClassOwnedTarget.
	if code, handled := maybeRouteBdByIDWithConfig(cityPath, cfg, rigName, bdArgs, stdout, stderr); handled {
		return code
	}
	if id, expectedAssignee, ok, err := parseBdReleaseIfCurrentArgs(bdArgs); ok || err != nil {
		if err != nil {
			fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		return doBdReleaseIfCurrent(cityPath, cfg, target, id, expectedAssignee, stdout, stderr)
	}

	// Disclose which store answers a read-only passthrough, so a zero-row
	// result is distinguishable from a true empty (gastownhall/gascity#5170).
	// resolveBdScopeTarget's priority chain (explicit --rig > explicit --city
	// > bead-prefix detect > -C/--directory > GC_RIG env > cwd > city)
	// silently picks a store on every one of those paths but the GC_RIG-
	// mismatch warning above; the common cwd-auto-detect case reached bd with
	// no diagnostic at all. Placed after the by-ID and release-if-current
	// arms above (rather than immediately after resolveBdScopeTarget) so it
	// names the store that actually serves the request: a class-owned `show`
	// on a split city is answered in process from the class's own binding by
	// maybeRouteBdByID, not from target, and disclosing target there would be
	// wrong for that one read. This is stderr-only and additive — bd's own
	// stdout (human or --json) is untouched, and it never changes the exit
	// code, matching the disclosure style #5162/#5167 established for the
	// sibling relocated-class invariant.
	if verb, _, ok := bdRelocatedClassVerb(bdArgs); ok && bdScopeDisclosureVerbs[verb] {
		fmt.Fprintf(stderr, "gc bd: answering from the %s store\n", scopeLabel(target)) //nolint:errcheck // best-effort stderr
	}

	if provider := rawBeadsProviderForScope(target.ScopeRoot, cityPath); !providerUsesBdStoreContract(provider) {
		fmt.Fprintf(stderr, "gc bd: only supported for bd-backed beads providers (resolved %q for %s)\n", provider, target.ScopeRoot) //nolint:errcheck // best-effort stderr
		if hint := bdProviderMismatchHint(target.ScopeRoot, provider); hint != "" {
			fmt.Fprintf(stderr, "  hint: %s\n", hint) //nolint:errcheck // best-effort stderr
		}
		return 1
	}

	// Pre-flight exact-ID guard for write-mutating subcommands (gcy-g4o).
	// bd's fuzzy/substring resolver can silently match a longer ID that
	// contains the supplied ID as a substring (e.g. "gcy-dv7" → "gcy-wisp-dv78").
	// Verify via BdStore.Get — which already enforces an exact-ID match —
	// before forwarding any mutation to the bd subprocess.
	//
	// Fail-closed: if the arg scanner reports ambiguity (unrecognized
	// value-consuming flag), the command is rejected rather than forwarded
	// unguarded.
	//
	// Tradeoff: only a genuine ErrIDCollision (bd returned a *different* bead
	// than requested) blocks the write. ErrNotFound and store-unavailable are
	// non-fatal — the write falls through to bd, which will produce its own
	// error if the bead truly does not exist. This preserves correctness for
	// legitimate flows (native heartbeat lease refresh, silent-fallback paths,
	// ephemeral/wisp rows, projection-lag writes) that proceed even when the
	// bead isn't yet visible through the read seam.
	//
	// Note: gc bd show (read passthrough) does NOT have this guard and still
	// substring-resolves. That is intentional — reads are non-destructive.
	//
	// guardStore/guardBeads capture the store this guard opens and the beads
	// it reads so the work-record close gate below can reuse them instead of
	// opening the store and re-fetching the same bead a second time.
	var (
		guardStore beads.Store
		guardBeads map[string]beads.Bead
	)
	if writeIDs, writeOK, ambiguous := bdMutationWriteIDs(bdArgs); writeOK {
		if ambiguous {
			fmt.Fprintf(stderr, "gc bd: cannot safely verify bead IDs (unrecognized flag in args %v); aborting to prevent substring-resolution mutation of the wrong bead\n", bdArgs) //nolint:errcheck // best-effort stderr
			return 1
		}
		if len(writeIDs) > 0 {
			store, storeErr := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
			// Store-unavailable: we cannot verify, but we must not block
			// legitimate writes. Fall through; bd will error on actual problems.
			if storeErr == nil {
				guardStore = store
				guardBeads = make(map[string]beads.Bead, len(writeIDs))
				// A bulk mutation (e.g. a maintenance order closing a batch of
				// stale wisps) reads every id in one bd show instead of one or
				// two bd forks per id. Only ids bd answered exactly are
				// accepted from the batch; the rest take the exact per-id Get
				// below, which is what tells a substring collision from an
				// absent bead.
				verifyIDs := writeIDs
				if getter, ok := store.(beads.ExactBatchGetter); ok && len(writeIDs) > 1 {
					if found, unresolved, batchErr := getter.GetExactBatch(writeIDs); batchErr == nil {
						for id, bead := range found {
							guardBeads[id] = bead
						}
						verifyIDs = unresolved
					}
				}
				for _, id := range verifyIDs {
					bead, getErr := store.Get(id)
					if errors.Is(getErr, beads.ErrIDCollision) {
						// bd resolved a different bead — block the write to prevent
						// mutating the wrong bead via substring resolution.
						fmt.Fprintf(stderr, "gc bd: bead %q resolved to a different bead ID (substring collision); aborting to prevent mutating the wrong bead\n", id) //nolint:errcheck // best-effort stderr
						return 1
					}
					if getErr == nil {
						guardBeads[id] = bead
					}
					// ErrNotFound or any other error: bead may be absent, ephemeral,
					// or the read seam differs from the write seam — fall through.
				}
			}
		}
	}

	// Work-record close gate (ADR-0009): a close routed through the SDK seam
	// must satisfy the typed work-record contract (gc.work_outcome present;
	// shipped ⇒ reachable commit or absolute artifact path). Warn-only by default;
	// blocks the close only when GC_WORK_RECORD_ENFORCE is set. Reuses the
	// store/beads the write-ID guard above already opened and read, and the
	// config the caller already loaded.
	if runWorkRecordCloseGate(bdArgs, target.ScopeRoot, cityPath, cfg, guardStore, guardBeads, stderr) {
		return 1
	}

	reapStaleBdExportJSONL(target.ScopeRoot)
	warnExternalBdOverrideDrift(stderr, cityPath, target)

	// Resolve the same binary every other bd path in the tree resolves for
	// this scope: the city scope, any rig that inherits the city backend, and
	// any scope bound to a complete storage binding all pin the bd build that
	// speaks that backend, and the passthrough must honor the pin or it hands
	// the command to an ambient bd that rejects the bound backend. Keying on
	// the target scope rather than the city keeps a rig that overrides the
	// city backend, and owns no binding of its own, on the ambient bd its
	// runtime env already implies.
	opts := bdEnvOptions{cityConfig: cfg, recovery: bdPassthroughRecovery(bdArgs)}
	bdPath, err := opts.resolveBdBinaryForScope(cityPath, target.ScopeRoot)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	env, err := bdCommandEnvWithOptions(cityPath, cfg, target, opts)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	env = workQueryEnvForDir(env, target.ScopeRoot)
	// A session closing work it claimed closes it under the identity the claim
	// recorded, so bd's assignee check passes without --force.
	if actor := closeActorForOwnClaim(bdArgs, guardBeads, os.Getenv, hookClaimEnvValue(env, "BEADS_ACTOR")); actor != "" {
		env = withEnvValue(env, "BEADS_ACTOR", actor)
	}

	comments := newCommentLedger(cityPath, cfg, target, bdPath, bdArgs, env)
	env, refused := comments.guardClose(bdArgs, env, stderr)
	if refused {
		return 1
	}

	if !stampOwner {
		added := comments.watchCommentAdd(bdArgs)
		bdCode := runBdSubprocessTee(bdPath, bdArgs, cityPath, target, env, stdout, stderr, added.savedOutput())
		code := clearReopenedWorkRecords(bdCode, bdArgs, guardStore, guardBeads, stderr)
		maybePrintBdReopenRoutedLine(bdCode, bdArgs, cfg, cityPath, target, guardStore, guardBeads, stdout)
		added.finish(bdCode, stderr)
		return code
	}
	// The owner label travels IN the create (bdCreateOwnerLabel for a single
	// create; bdCreateBatchWithOwner rewrites a --graph plan's nodes or a
	// --file batch's issues, gf-xid finding 1j): bd must never publish a bead
	// unowned, because federation.MayClaim accepts an unowned bead and a
	// concurrent city could claim a routed one between bd's create and a
	// follow-up label write, which no later label undoes. A child of a parent
	// owned by another city carries the parent's owner, read through the
	// configured store's live handle before anything is created; a parent
	// that cannot be read refuses the create. Under a bd database override the
	// configured store is not the create's store, so no parent is read there
	// and a create naming one carries nothing (the notice below says so).
	// Explicit database overrides remain conservative. For -C alone, ask the
	// same bd binary and environment as the create: bd owns store discovery,
	// including redirects, empty .beads directories, and selector precedence.
	override := bdOwnerLabelDatabaseOverride(bdArgs, env, true)
	if dir := extractBdDirectoryFlag(bdArgs); !override && strings.TrimSpace(dir) != "" {
		runner := &bdWatchRunner{bdPath: bdPath, dir: target.ScopeRoot, env: env, cityPath: cityPath, scopeRoot: target.ScopeRoot, stderr: stderr}
		matches, err := bdOwnerLabelDirectoryMatchesScope(context.Background(), runner.run, target.ScopeRoot, dir, env)
		override = !matches
		if err != nil {
			fmt.Fprintf(stderr, "gc bd: cannot verify owner-label store: %v\n", err) //nolint:errcheck // best-effort stderr
		}
	}
	var store beads.Store
	var parentRead func(string) (beads.Bead, error)
	if !override {
		parentRead = func(id string) (beads.Bead, error) {
			if store == nil {
				opened, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
				if err != nil {
					return beads.Bead{}, fmt.Errorf("opening the %s store: %w", scopeLabel(target), err)
				}
				store = opened
			}
			return beads.HandlesFor(store).Live.Get(id)
		}
	}
	// A --deps parent is resolved the way bd's create resolves it, by the
	// scoped bd itself (bdResolveCreateDepTarget), before the exact read.
	var resolveDep func(string) (string, error)
	if !override {
		var leading []string
		if i, hidden := bdVerbIndexAfterGlobals(bdArgs); !hidden && i > 0 {
			leading = bdArgs[:i]
		}
		runner := &bdWatchRunner{bdPath: bdPath, dir: target.ScopeRoot, env: env, cityPath: cityPath, scopeRoot: target.ScopeRoot, stderr: stderr}
		resolveDep = func(id string) (string, error) {
			return bdResolveCreateDepTarget(context.Background(), runner.run, leading, id)
		}
	}
	var carried bool
	if form, path := bdCreateBatchFile(bdArgs); form != bdBatchNone {
		// bd's directory selector changes the store, not the process cwd.
		rewrite, err := bdCreateBatchWithOwner(bdArgs, target.ScopeRoot, form, path, owner, parentRead)
		if err != nil {
			fmt.Fprintf(stderr, "gc bd: refusing to create: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		defer rewrite.cleanup()
		bdArgs, carried = rewrite.args, rewrite.carried
	} else {
		label, single, err := bdCreateOwnerLabel(parentRead, resolveDep, bdArgs, owner)
		if err != nil {
			fmt.Fprintf(stderr, "gc bd: refusing to create: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		if single {
			bdArgs = bdCreateArgvWithLabel(bdArgs, label)
		}
		carried = single
	}
	// Tee bd's stdout so the created ids can be read out of it; the operator
	// still sees every byte. Whatever bd reported it created is read back and
	// repaired where the create could not carry the label (a batch file gc
	// could not read, a plan node under a database override) or bd ignored
	// it, even when bd then exited non-zero (a batch that persisted some beads
	// and failed on a later one), and the create's exit code stays the exit
	// code: the repair is a follow-up write that reports its own outcome on
	// stderr. A create that carried nothing and named no bead is said out
	// loud whatever the exit code — after a failure, gc cannot tell "created
	// nothing" from "created some, in a shape gc does not read".
	var created bytes.Buffer
	code := runBdSubprocessTee(bdPath, bdArgs, cityPath, target, env, stdout, stderr, &created)
	ids := bdCreatedIDs(created.String())
	if len(ids) == 0 {
		if !carried {
			notice := bdOwnerLabelNotAppliedNotice
			if code != 0 {
				notice = bdOwnerLabelNotAppliedOnFailureNotice
			}
			fmt.Fprintln(stderr, notice) //nolint:errcheck // best-effort stderr
		}
		return code
	}
	if override {
		if !carried {
			fmt.Fprintln(stderr, "gc bd: owner label not applied (bd database selection overrides the configured scope; label the created beads in the selected database)") //nolint:errcheck // best-effort stderr
		}
		return code
	}
	if store == nil {
		opened, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
		if err != nil {
			if !carried {
				fmt.Fprintf(stderr, "gc bd: owner label not applied to %s: opening the %s store: %v\n", strings.Join(ids, ", "), scopeLabel(target), err) //nolint:errcheck // best-effort stderr
			}
			return code
		}
		store = opened
	}
	stampCreatedBeads(store, ids, owner, stderr)
	return code
}

// runBdSubprocess executes one bd invocation for doBd's passthrough handoff:
// it wires the operator's stdio, traces the call, and maps the outcome onto
// doBd's exit-code contract (bd's own exit code, or bdSilentFallbackExitCode
// when bd exited 0 but silently fell back to the on-disk store).
func runBdSubprocess(bdPath string, bdArgs []string, cityPath string, target execStoreTarget, env []string, stdout, stderr io.Writer) int {
	return runBdSubprocessTee(bdPath, bdArgs, cityPath, target, env, stdout, stderr, nil)
}

// runBdSubprocessTee is runBdSubprocess with bd's stdout additionally copied
// to stdoutTee (nil for none), for a caller that must read what bd printed —
// the owner-label stamp reads the created ids — without taking a byte of it
// away from the operator.
func runBdSubprocessTee(bdPath string, bdArgs []string, cityPath string, target execStoreTarget, env []string, stdout, stderr, stdoutTee io.Writer) int {
	dir := target.ScopeRoot
	cmd := exec.Command(bdPath, bdArgs...)
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	if stdoutTee != nil {
		// The tee comes FIRST: io.MultiWriter stops at the first failing
		// writer, and the operator's sink can close early (`| head`), which
		// must not cost the copy the stamp reads.
		cmd.Stdout = io.MultiWriter(stdoutTee, stdout)
	}
	// Tee stderr through a bounded head buffer alongside the operator's
	// pipe so we can scan it post-exec for bd's silent-fallback-to-on-disk
	// marker. Only stderr is teed: bd writes its auto-import banner there,
	// not to stdout. See gastownhall/gascity#2080 (update path) and #2079
	// (close path) — both go through this handoff.
	stderrScan := &headLimitedWriter{limit: bdStderrScanLimit}
	cmd.Stderr = io.MultiWriter(stderr, stderrScan)
	// env arrives resolved by the caller (bdCommandEnv + workQueryEnvForDir).
	cmd.Env = env

	// bd refuses `show --watch` in proxied-server mode, the default transport
	// for a new city, and bd cannot call back into gc. gc serves the watch
	// itself there by polling plain `bd show` reads; every other scope keeps
	// bd's own watch. Every bd call the watch makes goes through the same
	// trace and the same silent-fallback / dolt-start stderr checks as this
	// passthrough. See cmd_bd_show_watch.go.
	if req, ok := parseBdShowWatchArgs(bdArgs); ok && bdScopeRefusesShowWatch(cityPath, target, cmd.Env) {
		return serveBdShowWatch(req, &bdWatchRunner{
			bdPath: bdPath, dir: cmd.Dir, env: cmd.Env,
			cityPath: cityPath, scopeRoot: target.ScopeRoot, stderr: stderr,
		}, stdout, stderr)
	}

	traceStart := time.Now()
	cacheexec.GuardCachedExecCommand(context.Background(), cmd)
	runErr := cmd.Run()
	traceExit := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			traceExit = exitErr.ExitCode()
		} else {
			traceExit = -1
		}
	}
	beads.TraceBDCall("go:gc-bd-passthrough", target.ScopeRoot, bdArgs, traceStart, traceExit, runErr)

	if runErr != nil {
		if traceExit > 0 {
			if bdOutputSuggestsConflictingDoltStart(stderrScan.String()) &&
				bdScopeDoltIsGcManaged(cityPath, target.ScopeRoot) {
				fmt.Fprintln(stderr, bdDoltStartConflictUserMessage) //nolint:errcheck // best-effort stderr
			}
			return traceExit
		}
		fmt.Fprintf(stderr, "gc bd: %v\n", runErr) //nolint:errcheck // best-effort stderr
		return 1
	}

	// bd exited 0 — but if its stderr shows the silent fallback to on-disk
	// auto-import, the managed Dolt server was unreachable and any write in
	// this command was dropped (managed Gas City sets BD_EXPORT_AUTO=false;
	// see applyExportSuppressionEnv in cmd/gc/bd_env.go). Surface that as a
	// hard error instead of a misleading exit 0. One check here covers the
	// whole bd-write-persistence quad (gastownhall/gascity#2079 / #2080 /
	// #2149 / #2150) because every bd subcommand routes through this
	// handoff. A non-zero bd exit is intentionally left to the block above:
	// the existing transport-retry classifier already handles the
	// timeout+marker case, and overriding a real bd exit code here would
	// mask it. (Root cause fixed upstream in beads post-#3691; this surfaces
	// the symptom for deployments still on stable bd builds.)
	if bdOutputIndicatesSilentFallback(stderrScan.String()) {
		fmt.Fprintln(stderr, bdSilentFallbackUserMessage) //nolint:errcheck // best-effort stderr
		return bdSilentFallbackExitCode
	}

	return 0
}

func parseBdReleaseIfCurrentArgs(args []string) (id, expectedAssignee string, ok bool, err error) {
	if len(args) == 0 || args[0] != "release-if-current" {
		return "", "", false, nil
	}
	if len(args) != 3 || invalidBdReleaseIfCurrentArg(args[1]) || invalidBdReleaseIfCurrentArg(args[2]) {
		return "", "", true, fmt.Errorf("usage: gc bd release-if-current <issue-id> <assignee>")
	}
	return args[1], args[2], true, nil
}

func invalidBdReleaseIfCurrentArg(value string) bool {
	return value == "" || strings.IndexFunc(value, unicode.IsSpace) >= 0
}

// bdMutationWriteIDs extracts all positional bead IDs from a bd write-mutation
// command (update, close, reopen, delete, heartbeat) and reports whether the
// scan was unambiguous.
//
// Returns:
//   - ids: all positional (non-flag) tokens after the subcommand; may be empty.
//   - ok: false if args is empty or the subcommand is not a write-mutation.
//   - ambiguous: true if the scanner encountered an unrecognized flag that
//     might consume the next argument as its value. In that case the caller
//     must fail-closed — forwarding the command unguarded risks the original
//     substring-resolution bug (gcy-g4o).
//
// The scanner has complete knowledge of every value-consuming flag for each
// subcommand (sourced from `bd <sub> --help`). Unknown flags that start with
// "-" and do not contain "=" are treated as potentially value-consuming, which
// triggers ambiguous=true. Boolean flags (no value) are fine to ignore.
// The "--" terminator is respected: everything after it is positional.
// heartbeat has no command-specific flag manifest; the native verb accepts
// global flags, including leading flags preserved by rewriteBdHeartbeatArgs.
//
// All returned IDs must be verified via BdStore.Get (exact-ID guard) before
// the mutation is forwarded to the bd subprocess.
func bdMutationWriteIDs(args []string) (ids []string, ok bool, ambiguous bool) {
	args = bdCommandFirstArgs(args)
	if len(args) == 0 {
		return nil, false, false
	}
	sub := args[0]
	switch sub {
	case "update", "close", "reopen", "delete", "heartbeat":
	default:
		return nil, false, false
	}

	// The flag sets are the complete value-consuming and boolean (no-value)
	// flags for this subcommand, in both long and short form, sourced from
	// `bd <sub> --help` (bd 1.3.2, 2026-10-24). Unknown flags not in either set
	// make the scan ambiguous. heartbeat has no manifest of its own; it takes
	// the global flag sets.
	valueFlags, boolFlags := bdSubcmdValueFlags(sub), bdSubcmdBoolFlags(sub)
	if valueFlags == nil {
		valueFlags = bdflags.GlobalValueFlags()
	}
	if boolFlags == nil {
		boolFlags = bdflags.GlobalBoolFlags()
	}
	ids, ambiguous = bdScanPositionalIDs(args[1:], valueFlags, boolFlags, nil)
	if ambiguous {
		return nil, true, true
	}
	return ids, true, false
}

// bdScanPositionalIDs is the fail-closed argv scan behind bdMutationWriteIDs
// and bdByIDReadSubjects: it returns the positional tokens of rest — the argv
// AFTER the subcommand — as the bead ids the invocation addresses.
//
// valueFlags and boolFlags are the subcommand's complete flag manifest. A flag
// in neither set might consume the next token, which would then be read as a
// bead id, so the scan stops and reports ambiguous instead of guessing.
// idValueFlags names the value flags whose value is itself an addressed id
// (`show --id <id>`); nil means no flag value is ever a subject.
func bdScanPositionalIDs(rest []string, valueFlags, boolFlags, idValueFlags map[string]bool) (ids []string, ambiguous bool) {
	positional := false // true after "--"
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if positional {
			if arg != "" {
				ids = append(ids, arg)
			}
			continue
		}
		if arg == "--" {
			positional = true
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			// Positional token — a bead ID (or batch of IDs).
			if arg != "" {
				ids = append(ids, arg)
			}
			continue
		}
		// Flag token.
		// --flag=value form: value is embedded, no next-arg consumed.
		if name, value, inline := strings.Cut(arg, "="); inline {
			if idValueFlags[name] && value != "" {
				ids = append(ids, value)
			}
			continue
		}
		// Strip leading dashes to get the flag name for lookup.
		flagName := strings.TrimLeft(arg, "-")
		// Reconstruct the canonical long or short form for set membership.
		longForm := "--" + flagName
		shortForm := "-" + flagName // only meaningful when flagName is 1 char

		if valueFlags[longForm] || (len(flagName) == 1 && valueFlags[shortForm]) {
			// Known value-consuming flag: skip its value argument, unless the
			// value is itself an addressed id.
			i++
			if idValueFlags[arg] && i < len(rest) && rest[i] != "" {
				ids = append(ids, rest[i])
			}
			continue
		}
		if boolFlags[longForm] || (len(flagName) == 1 && boolFlags[shortForm]) {
			// Known boolean flag: no value to skip.
			continue
		}
		// Unknown flag. It might consume a value argument that looks like a
		// bead ID. Fail-closed: report ambiguity so the caller can reject.
		return nil, true
	}
	return ids, false
}

// bdCommandFirstArgs projects leading global flags after the command and expands
// recognized shorthand so the close guards inspect the same flags as bd.
// The subprocess still receives the caller's original argument order.
func bdCommandFirstArgs(args []string) []string {
	i, hidden := bdVerbIndexAfterGlobals(args)
	if hidden || i < 0 {
		return args
	}
	values, bools := bdSubcmdValueFlags(args[i]), bdSubcmdBoolFlags(args[i])
	if values == nil {
		values = bdflags.GlobalValueFlags()
	}
	if bools == nil {
		bools = bdflags.GlobalBoolFlags()
	}
	expanded := make([][]string, len(args))
	unknown := make([]bool, len(args))
	bdCommandFlagTokens(args, args[i], func(slot int, name, value string, inline bool) {
		if !values[name] && !bools[name] {
			unknown[slot] = true
			return
		}
		if inline {
			name += "=" + value
		}
		expanded[slot] = append(expanded[slot], name)
	})
	out := make([]string, 0, len(args))
	out = append(out, args[i])
	for slot, arg := range args {
		if slot == i {
			continue
		}
		if len(expanded[slot]) > 0 && !unknown[slot] {
			out = append(out, expanded[slot]...)
		} else {
			out = append(out, arg)
		}
	}
	return out
}

// bdSubcmdValueFlags returns the set of value-consuming flag names (in
// "--long" / "-s" form) for the given bd write-mutation subcommand. Backed
// by internal/bdflags, the single source of truth shared with the `gc
// lint` bd-flag validation check, so the two cannot drift apart.
func bdSubcmdValueFlags(sub string) map[string]bool {
	return bdflags.ValueFlags(sub)
}

// bdSubcmdBoolFlags returns the set of boolean (no-value) flag names for the
// given bd write-mutation subcommand. Backed by internal/bdflags, the
// single source of truth shared with the `gc lint` bd-flag validation
// check, so the two cannot drift apart.
func bdSubcmdBoolFlags(sub string) map[string]bool {
	return bdflags.BoolFlags(sub)
}

// bdMutationWriteID is a compatibility shim retained for callers that only
// need the first ID. Prefer bdMutationWriteIDs for new code.
func bdMutationWriteID(args []string) (string, bool) {
	ids, ok, ambiguous := bdMutationWriteIDs(args)
	if !ok || ambiguous || len(ids) == 0 {
		return "", false
	}
	return ids[0], true
}

func doBdReleaseIfCurrent(cityPath string, cfg *config.City, target execStoreTarget, id, expectedAssignee string, stdout, stderr io.Writer) int {
	store, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd release-if-current: opening store: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	releaser, ok := store.(beads.ConditionalAssignmentReleaser)
	if !ok {
		fmt.Fprintf(stderr, "gc bd release-if-current: %v for %T\n", beads.ErrConditionalReleaseUnsupported, store) //nolint:errcheck // best-effort stderr
		return 1
	}
	released, err := releaser.ReleaseIfCurrent(id, expectedAssignee)
	if err != nil {
		if errors.Is(err, beads.ErrBDSilentFallback) {
			fmt.Fprintf(stderr, "gc bd release-if-current: %v\n", err) //nolint:errcheck // best-effort stderr
			fmt.Fprintln(stderr, bdSilentFallbackUserMessage)          //nolint:errcheck // best-effort stderr
			return bdSilentFallbackExitCode
		}
		fmt.Fprintf(stderr, "gc bd release-if-current: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if released {
		fmt.Fprintln(stdout, "released") //nolint:errcheck // best-effort stdout
		return 0
	}
	fmt.Fprintln(stdout, "skipped") //nolint:errcheck // best-effort stdout
	return 0
}

func resolveBdCity(cityName string) (string, error) {
	if strings.TrimSpace(cityName) != "" {
		return validateCityPath(cityName)
	}
	ctx, err := resolveContextMode(contextResolutionMode{cityOnly: true})
	return ctx.CityPath, err
}

// extractBdScopeFlags extracts gc-owned --city/--rig flags from the raw
// argument list and returns the requested city, rig, and remaining bd args.
// It also falls back to cobra's persistent globals for "gc --city X --rig Y bd".
func extractBdScopeFlags(args []string) (string, string, []string) {
	var cityName string
	var rigName string
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--city" && i+1 < len(args):
			cityName = args[i+1]
			i++
			continue
		case strings.HasPrefix(args[i], "--city="):
			cityName = strings.TrimPrefix(args[i], "--city=")
			continue
		case args[i] == "--rig" && i+1 < len(args):
			rigName = args[i+1]
			i++
			continue
		case strings.HasPrefix(args[i], "--rig="):
			rigName = strings.TrimPrefix(args[i], "--rig=")
			continue
		}
		rest = append(rest, args[i])
	}
	if cityName == "" && cityFlag != "" {
		cityName = cityFlag
	}
	if rigName == "" && rigFlag != "" {
		rigName = rigFlag
	}
	return cityName, rigName, rest
}

// extractRigFlag extracts --rig <name> from the argument list and returns
// the rig name and remaining args. Also checks the global rigFlag set by
// cobra's persistent flag parsing (for "gc --rig foo bd list" syntax).
func extractRigFlag(args []string) (string, []string) {
	_, rigName, rest := extractBdScopeFlags(args)
	return rigName, rest
}

// extractBdDirectoryFlag returns the -C / --directory value from bd passthrough
// args, or "" if not present. The flag is left in args so bd itself still sees it.
func extractBdDirectoryFlag(args []string) string {
	value, _, _ := bdDirectoryFlag(args)
	return value
}

// bdDirectoryFlag returns the effective directory and its original argv slot.
func bdDirectoryFlag(args []string) (value string, slot int, attached bool) {
	slot = -1
	command, slots := "", make([]int, len(args))
	for i := range slots {
		slots[i] = i
	}
	aliases := map[string]string{
		"new": "create", "done": "close", "view": "show",
		"protomolecule": "mol", "dep rm": "dep remove",
	}
	// Remove each command word as Cobra does, retaining original argv slots.
	// Only known command paths establish which following tokens are values.
	for {
		i, hidden := bdVerbIndexAfterGlobals(args)
		if hidden || i < 0 {
			break
		}
		next := strings.TrimSpace(command + " " + args[i])
		if canonical, ok := aliases[next]; ok {
			next = canonical
		}
		hasChildren := false
		for _, known := range bdflags.Subcommands() {
			if strings.HasPrefix(known, next+" ") {
				hasChildren = true
				break
			}
		}
		if !bdflags.Known(next) && !hasChildren {
			// The verb itself is known to be positional. For an unlisted
			// command, scan only globals until an unknown flag obscures
			// whether its next token is a value.
			args = append(append([]string{}, args[:i]...), args[i+1:]...)
			slots = append(append([]int{}, slots[:i]...), slots[i+1:]...)
			break
		}
		command = next
		args = append(append([]string{}, args[:i]...), args[i+1:]...)
		slots = append(append([]int{}, slots[:i]...), slots[i+1:]...)
		if !hasChildren {
			break
		}
	}
	values, bools := bdflags.ValueFlags(command), bdflags.BoolFlags(command)
	if values == nil {
		values, bools = bdflags.GlobalValueFlags(), bdflags.GlobalBoolFlags()
	}
	if command == "create" {
		for flag := range bdCreateHiddenValueFlags {
			values[flag] = true
		}
	}
	uncertain := false
	bdCommandFlagTokens(args, command, func(i int, name, v string, inline bool) {
		if !values[name] && !bools[name] && name != bdNoOwnerLabelFlag {
			uncertain = true
		}
		if uncertain || (name != "-C" && name != "--directory") {
			return
		}
		switch {
		case inline:
			value = v
		case i+1 < len(args):
			i++
			value = args[i]
		default:
			return
		}
		slot, attached = slots[i], inline
	})
	return value, slot, attached
}

// absoluteBdDirectoryFlag anchors the selector before gc changes the child's cwd.
func absoluteBdDirectoryFlag(args []string) ([]string, error) {
	value, slot, attached := bdDirectoryFlag(args)
	if slot < 0 || strings.TrimSpace(value) == "" || filepath.IsAbs(value) {
		return args, nil
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return nil, err
	}
	out := append([]string(nil), args...)
	if attached {
		out[slot] = out[slot][:len(out[slot])-len(value)] + absolute
	} else {
		out[slot] = absolute
	}
	return out, nil
}

// absoluteBdInputFiles anchors document inputs before the child changes cwd.
// Acceptance is literal text in bd, so it must never be rewritten as a path.
func absoluteBdInputFiles(args []string) ([]string, error) {
	verb, _ := bdflags.SplitGlobalFlags(args)
	if verb != "create" && verb != "update" {
		return args, nil
	}
	out := slices.Clone(args)
	var pathErr error
	bdCommandFlagTokens(args, verb, func(slot int, name, value string, inline bool) {
		if pathErr != nil || (name != "--body-file" && name != "--design-file") {
			return
		}
		if !inline {
			slot++
			if slot >= len(args) {
				return // bd reports the missing flag value.
			}
			value = args[slot]
		}
		if value == "" || value == "-" || filepath.IsAbs(value) {
			return
		}
		absolute, err := filepath.Abs(value)
		if err != nil {
			pathErr = fmt.Errorf("%s %q: %w", name, value, err)
			return
		}
		if inline {
			out[slot] = name + "=" + absolute
		} else {
			out[slot] = absolute
		}
	})
	return out, pathErr
}

// resolveBdScopeTarget determines the canonical scope root for a bd command.
// Priority: explicit rig name > explicit city > bead prefix auto-detection > -C dir rig match > GC_RIG env > enclosing rig > city root.
//
// stderr receives a best-effort warning when a set-but-unresolvable GC_RIG is
// discarded (see the GC_RIG block below); pass io.Discard when the caller does
// not care.
// bdScopeRoutingArgs excludes identity and close-reason values from store
// selection while retaining bead selectors such as --id and --parent.
func bdScopeRoutingArgs(args []string) []string {
	candidates := slices.Clone(args)
	verb, _ := bdflags.SplitGlobalFlags(args)
	bdCommandFlagTokens(args, verb, func(slot int, name, _ string, inline bool) {
		if name != "--actor" && name != "--reason" && (verb != "close" || name != "-r") {
			return
		}
		candidates[slot] = ""
		if !inline && slot+1 < len(candidates) {
			candidates[slot+1] = ""
		}
	})
	return candidates
}

func resolveBdScopeTarget(cfg *config.City, cityPath, rigName string, args []string, cityExplicit bool, stderr io.Writer) (execStoreTarget, error) {
	resolveRigPaths(cityPath, cfg.Rigs)
	if rigName != "" {
		rig, ok := rigByName(cfg, rigName)
		if !ok {
			return execStoreTarget{}, fmt.Errorf("rig %q not found", rigName)
		}
		if strings.TrimSpace(rig.Path) == "" {
			return execStoreTarget{}, fmt.Errorf("rig %q is declared but has no path binding — run `gc rig add <dir> --name %s` to bind it before scoping bd commands", rig.Name, rig.Name)
		}
		return bdRigScopeTarget(cityPath, rig), nil
	}

	cityTarget := bdCityScopeTarget(cityPath, cfg)

	// An explicit --city pins the city store, symmetric with explicit --rig:
	// a deliberate city scope must never be silently downgraded to a rig store
	// by bead-prefix / GC_RIG-env / cwd auto-detection below. Without this,
	// `gc bd --city <path> list` returned cwd/rig-scoped results, mis-scoping
	// scripts that trusted the flag. (gastownhall/gascity#3410)
	if cityExplicit {
		return cityTarget, nil
	}

	cityPrefix := config.EffectiveHQPrefix(cfg)
	candidates := bdScopeRoutingArgs(args)
	if cityPrefix != "" {
		for _, arg := range candidates {
			if strings.HasPrefix(arg, "-") || beadPrefix(cfg, arg) != cityPrefix {
				continue
			}
			if bdBeadExists(cityPath, cfg, cityTarget, arg) {
				return cityTarget, nil
			}
		}
	}

	// Auto-detect from bead IDs in args, but only accept candidates that
	// actually exist in the resolved rig store. This keeps hyphenated flag
	// values and other non-ID args from silently retargeting the command.
	// Unbound rigs are skipped so we don't alias them to the city store.
	for _, arg := range candidates {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if rig, ok := bdRigForArg(cfg, arg); ok {
			if strings.TrimSpace(rig.Path) == "" {
				continue
			}
			target := bdRigScopeTarget(cityPath, rig)
			if bdBeadExists(cityPath, cfg, target, arg) {
				return target, nil
			}
		}
	}

	// Honor -C / --directory passed to bd: if it names a path inside a
	// registered rig, use that rig's store. This lets `gc bd create -C
	// /path/to/packs-rig ...` route to the packs rig even when GC_RIG
	// or cwd point elsewhere. The flag stays in bdArgs so bd itself still
	// sees it and changes directory accordingly.
	if cdDir := extractBdDirectoryFlag(args); cdDir != "" {
		if rig, ok, err := resolveRigForDir(cfg, cityPath, cdDir); err != nil {
			return execStoreTarget{}, err
		} else if ok {
			return bdRigScopeTarget(cityPath, rig), nil
		}
	}

	// Honor GC_RIG env (set by the controller on every rig agent) when no
	// explicit --rig flag was given and no bead-ID in the args matched a
	// specific store. This is a weaker signal than an explicit flag or a
	// bead-prefix hit, but a stronger default than cwd: the controller sets
	// GC_RIG reliably, while cwd detection fails for polecat worktrees (they
	// live under .gc/worktrees/, not the configured rig path).
	// Priority: explicit --rig > bead-prefix detect > GC_RIG env > cwd > city.
	gcRigDiscarded := ""
	if gcRig := strings.TrimSpace(os.Getenv("GC_RIG")); gcRig != "" {
		if rig, ok := rigByName(cfg, gcRig); ok && strings.TrimSpace(rig.Path) != "" {
			return bdRigScopeTarget(cityPath, rig), nil
		}
		// GC_RIG names an unknown or unbound rig. Unlike an explicit --rig
		// (which exits 1 on the identical value), we do not error: falling
		// through to cwd/city keeps cross-city queries working from rig agents
		// whose GC_RIG names a rig this city does not bind. But the discard
		// must not be silent — a stale or typo'd GC_RIG would otherwise
		// redirect a query to a different store than the operator intended with
		// no diagnostic, while the same value via --rig fails loudly. Record it
		// and warn below, naming the store actually answered.
		gcRigDiscarded = gcRig
	}

	target := cityTarget
	if rig, ok, err := bdRigFromCwd(cfg, cityPath); err != nil {
		return execStoreTarget{}, err
	} else if ok {
		// resolveRigForDir already skips unbound rigs, so rig.Path is
		// guaranteed non-empty here.
		target = bdRigScopeTarget(cityPath, rig)
	}

	if gcRigDiscarded != "" {
		fmt.Fprintf(stderr, "gc bd: warning: GC_RIG=%q does not name a bound rig in this city; ignoring it and answering from the %s store instead (the same value via --rig would exit 1)\n", gcRigDiscarded, scopeLabel(target)) //nolint:errcheck // best-effort stderr
	}
	return target, nil
}

// bdScopeDisclosureVerbs are the bd read-only passthrough verbs whose
// resolved store gets announced on stderr (gastownhall/gascity#5170). Scoped
// to reads: a write verb's effect is directly observable (the record it
// touched can be re-read), while a read verb's silence is exactly what makes
// an empty answer indistinguishable from "no matches in the store that was
// asked."
var bdScopeDisclosureVerbs = map[string]bool{
	"list":   true,
	"ready":  true,
	"search": true,
	"show":   true,
}

// scopeLabel renders a store target for operator-facing diagnostics, e.g.
// `city` or `rig "packs"`.
func scopeLabel(t execStoreTarget) string {
	if t.ScopeKind == "rig" && strings.TrimSpace(t.RigName) != "" {
		return fmt.Sprintf("rig %q", t.RigName)
	}
	return t.ScopeKind
}

func bdRigForArg(cfg *config.City, arg string) (config.Rig, bool) {
	if prefix := beadPrefix(cfg, arg); prefix != "" {
		return findRigByPrefix(cfg, prefix)
	}
	return config.Rig{}, false
}

func bdRigFromCwd(cfg *config.City, cityPath string) (config.Rig, bool, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return config.Rig{}, false, nil
	}
	return resolveRigForDir(cfg, cityPath, cwd)
}

func bdRigScopeTarget(cityPath string, rig config.Rig) execStoreTarget {
	return execStoreTarget{
		ScopeRoot: resolveStoreScopeRoot(cityPath, rig.Path),
		ScopeKind: "rig",
		Prefix:    rig.EffectivePrefix(),
		RigName:   rig.Name,
	}
}

func bdCityScopeTarget(cityPath string, cfg *config.City) execStoreTarget {
	return execStoreTarget{
		ScopeRoot: resolveStoreScopeRoot(cityPath, cityPath),
		ScopeKind: "city",
		Prefix:    config.EffectiveHQPrefix(cfg),
	}
}
