// Package workrecord holds the ADR-0009 work-record close contract: the rule
// that closing a work bead must leave a typed, machine-checkable record of what
// the work produced.
//
// The bead must carry a typed gc.work_outcome, and a "shipped" outcome must
// point at a commit reachable on gc.work_branch or an absolute artifact path.
// A "ran" outcome records an operational run without a deliverable, and a
// "staged" outcome records finished work handed back for a read; like "ran" it
// needs no commit and no path. A shipped close without a delivery record is a
// machine-checkable violation.
//
// The contract ships warn-only by default — violations are logged but the close
// proceeds — so existing open beads migrate without breakage. Set
// GC_WORK_RECORD_ENFORCE to a truthy value to make violations block the close.
//
// # Why this is a package and not a CLI detail
//
// A bead closes through more than one per-bead door: `gc bd close` and
// `gc bd update --status closed` on the CLI plane, POST /v0/bead/{id}/close and
// a closed-status POST /v0/bead/{id}/update (or its PATCH /v0/bead/{id} alias)
// on the HTTP plane. Every such door has to ask the same question of the same
// population, or the ungated door becomes the way closes get done. Bulk
// teardown — the paths that close a whole workflow root or scope at once
// through beads.Store.CloseAll — is deliberately not a door in this sense, on
// either plane; see humaHandleBeadDelete in internal/api for the rationale that
// covers it. This package owns the question — which beads the contract
// covers, what a valid record looks like, whether enforcement is on — and each
// plane owns only its own plumbing: argv projection and stderr in cmd/gc, the
// resolved owner store and the 409 in internal/api.
package workrecord

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/git"
)

// EnforceEnvVar gates whether work-record violations block the close (enforce)
// or are logged only (warn-only, the default).
const EnforceEnvVar = "GC_WORK_RECORD_ENFORCE"

// EnforceEnabled reports whether the close gate should block closes that violate
// the work-record contract, rather than only warning.
func EnforceEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnforceEnvVar))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ValidOutcome reports whether v is a typed work-record close
// dispositions. The vocabulary is owned here (the consumer), not in beadmeta,
// per that package's data-only convention.
func ValidOutcome(v string) bool {
	switch v {
	case beadmeta.WorkOutcomeShipped, beadmeta.WorkOutcomeRan, beadmeta.WorkOutcomeNoOp,
		beadmeta.WorkOutcomeBlocked, beadmeta.WorkOutcomeAbandoned, beadmeta.WorkOutcomeStaged:
		return true
	default:
		return false
	}
}

// Gated reports whether the work-record close contract applies to bead. It
// applies to worker-claimable work units — plain task beads — and deliberately
// NOT to control/structural beads (anything carrying gc.kind: workflow roots,
// scope/run/check/drain steps, etc.) or non-task beads (convoy, message). Those
// use the disjoint control-plane gc.outcome vocabulary and are closed by the
// dispatch engine, not by a worker reporting a work outcome.
func Gated(bead beads.Bead) bool {
	if t := strings.TrimSpace(bead.Type); t != "" && t != "task" {
		return false
	}
	if strings.TrimSpace(bead.Metadata[beadmeta.KindMetadataKey]) != "" {
		return false
	}
	return true
}

// ValidateOnClose checks bead against the typed work-record contract and returns
// a human-readable message for each violation (empty slice ⇒ the bead satisfies
// the contract). commitReachable reports whether a commit SHA is an ancestor of
// a branch; it is injected so the rule is unit-testable without a real repo. The
// caller is responsible for scoping (Gated).
func ValidateOnClose(bead beads.Bead, commitReachable func(commit, branch string) bool) []string {
	outcome := strings.TrimSpace(bead.Metadata[beadmeta.WorkOutcomeMetadataKey])
	if outcome == "" {
		return []string{fmt.Sprintf("missing %s (want one of shipped|ran|no-op|blocked|abandoned|staged)", beadmeta.WorkOutcomeMetadataKey)}
	}
	if !ValidOutcome(outcome) {
		return []string{fmt.Sprintf("invalid %s=%q (want one of shipped|ran|no-op|blocked|abandoned|staged)", beadmeta.WorkOutcomeMetadataKey, outcome)}
	}
	if outcome != beadmeta.WorkOutcomeShipped {
		// ran / no-op / blocked / abandoned / staged carry their result in the
		// close-reason; no commit artifact is required.
		return nil
	}
	commit := strings.TrimSpace(bead.Metadata[beadmeta.WorkCommitMetadataKey])
	if strings.HasPrefix(commit, "/") {
		return nil // an artifact path is a work record, not a git revision
	}
	branch := strings.TrimSpace(bead.Metadata[beadmeta.WorkBranchMetadataKey])
	var violations []string
	if commit == "" {
		violations = append(violations, fmt.Sprintf("%s=shipped requires %s (a commit or absolute artifact path starting with /); use %s=ran for a completed run without a deliverable", beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkCommitMetadataKey, beadmeta.WorkOutcomeMetadataKey))
	}
	if branch == "" {
		violations = append(violations, fmt.Sprintf("%s=shipped requires %s for a git commit (not for an absolute artifact path in %s)", beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkBranchMetadataKey, beadmeta.WorkCommitMetadataKey))
	}
	if commit != "" && branch != "" {
		dir := strings.TrimSpace(bead.Metadata[beadmeta.WorkRepoDirMetadataKey])
		if dir != "" && !filepath.IsAbs(dir) {
			return []string{fmt.Sprintf("%s must be an absolute directory, got %q", beadmeta.WorkRepoDirMetadataKey, dir)}
		}
		if !commitReachable(commit, branch) {
			message := fmt.Sprintf("%s %s is not reachable on %s %s", beadmeta.WorkCommitMetadataKey, commit, beadmeta.WorkBranchMetadataKey, branch)
			if dir != "" {
				message += fmt.Sprintf(" in %q", dir)
			}
			violations = append(violations, message)
		}
	}
	return violations
}

// ValidateInRepo checks a record in the checkout selected by RepoDirFor and
// the caller's legacy fallback. unverified reports that no checkout was known
// when validation required a Git probe.
func ValidateInRepo(ctx context.Context, bead beads.Bead, repoDir string, reachable func(context.Context, string, string, string) bool) (violations []string, unverified bool) {
	violations = ValidateOnClose(bead, func(commit, branch string) bool {
		if repoDir == "" {
			unverified = true
			return true
		}
		if strings.TrimSpace(bead.Metadata[beadmeta.WorkRepoDirMetadataKey]) != "" {
			return reachableInRecordedRepo(ctx, repoDir, commit, branch)
		}
		return reachable(ctx, repoDir, commit, branch)
	})
	return violations, unverified
}

// reachableInRecordedRepo accepts ancestors of the local or origin branch and
// the exact tip of the named branch on any other remote. Query full ref names:
// Git's short-name resolution could mistake a tag or a remote for a local branch.
func reachableInRecordedRepo(ctx context.Context, dir, commit, branch string) bool {
	if strings.HasPrefix(commit, "-") || strings.HasPrefix(branch, "-") {
		return false
	}
	local := "refs/heads/" + branch
	refs, err := localGit(ctx, dir, "for-each-ref", "--format=%(objecttype)%09%(objectname)%09%(refname)%09%(symref)", local, "refs/remotes/**/"+branch).Output()
	if err != nil || len(refs) == 0 {
		return false
	}
	out, err := localGit(ctx, dir, "remote").Output()
	if err != nil {
		return false
	}
	remotes := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	for line := range strings.SplitSeq(string(refs), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 4 || fields[0] != "commit" || fields[3] != "" {
			continue
		}
		oid, ref := fields[1], fields[2]
		ancestorOK := ref == local
		if !ancestorOK {
			tracking, ok := strings.CutPrefix(ref, "refs/remotes/")
			remote := trackingRemote(tracking, remotes)
			if !ok || tracking != remote+"/"+branch {
				continue
			}
			ancestorOK = remote == "origin"
		}
		if strings.EqualFold(oid, commit) || (ancestorOK && localGit(ctx, dir, "merge-base", "--is-ancestor", commit, oid).Run() == nil) {
			return true
		}
	}
	return false
}

// A remote name can contain slashes. Take the longest configured prefix, or
// the conventional first component for a tracking ref with no configured remote.
func trackingRemote(tracking string, remotes []string) string {
	name, _, _ := strings.Cut(tracking, "/")
	for _, remote := range remotes {
		if len(remote) > len(name) && strings.HasPrefix(tracking, remote+"/") {
			name = remote
		}
	}
	return name
}

func localGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(git.SanitizedEnv(), "GIT_NO_LAZY_FETCH=1")
	return cmd
}

// PreferredReachabilityRef decides which ref CommitReachableOnBranch should
// check commit-reachability against: refs/remotes/origin/<branch> when it
// resolves, otherwise the bare branch name. gitrevisions precedence puts a
// local refs/heads/<branch> ahead of any remote-tracking ref, but the
// worktree named by gc.work_dir is rarely the one whose local branch tip
// actually moves — a refinery or polecat that merges/pushes from a different
// worktree advances the remote-tracking ref, never the local one checked out
// elsewhere. Resolving against the local ref alone reports a landed commit as
// unreachable until something happens to fast-forward it, which in that
// topology may be never (gastownhall/gascity#5037).
//
// remoteRefResolves is injected so the decision is unit-testable without a
// real git repository; the only production caller runs
// `git rev-parse --verify --quiet <ref>`. Kept as a separate probe rather
// than a fallback on the merge-base exit code so the caller can distinguish
// "no such ref" from "not reachable"; see CommitReachableOnEitherRef.
func PreferredReachabilityRef(branch string, remoteRefResolves func(ref string) bool) string {
	if remote := "refs/remotes/origin/" + branch; remoteRefResolves(remote) {
		return remote
	}
	return branch
}

// CommitReachableOnEitherRef reports whether a commit is reachable from the
// branch's remote-tracking ref OR from the branch itself. The remote-tracking
// ref is probed first (see PreferredReachabilityRef) because it is the ref
// that actually advances in a refinery/polecat topology; the bare branch name
// is then still checked, because ADR-0009's contract is that the commit is
// reachable on gc.work_branch — not that it has been pushed. Checking only the
// remote ref would reject a commit that is genuinely on the local branch but
// sits ahead of (or was never pushed to) origin, a false negative in the exact
// mirror image of gastownhall/gascity#5037.
//
// Both probes are injected so the decision is unit-testable without a real git
// repository. The local ref is never probed twice.
func CommitReachableOnEitherRef(branch string, remoteRefResolves, reachableOnRef func(ref string) bool) bool {
	ref := PreferredReachabilityRef(branch, remoteRefResolves)
	if reachableOnRef(ref) {
		return true
	}
	if ref == branch {
		return false
	}
	return reachableOnRef(branch)
}

// CommitReachableOnBranch reports whether commit is an ancestor of branch in the
// git repository at repoDir, running the probes under context.Background().
// Callers that hold a request or command context should use
// CommitReachableOnBranchContext instead so a canceled caller stops the git
// processes rather than leaving them to finish alone.
func CommitReachableOnBranch(repoDir, commit, branch string) bool {
	return CommitReachableOnBranchContext(context.Background(), repoDir, commit, branch)
}

// CommitReachableOnBranchContext reports whether commit is an ancestor of branch
// in the git repository at repoDir (worktrees share one object store, so any
// worktree dir resolves refs across the repo). A non-nil error from git — bad
// repo, unknown ref, unknown commit — reads as "not reachable". A commit/branch
// that looks like a flag (leading "-") is rejected outright so a malformed
// metadata value can never be parsed as a git option. See
// CommitReachableOnEitherRef for how branch is resolved to the refs that can
// prove reachability.
//
// ctx bounds the git processes: canceling it kills a probe in flight, and a
// context that is already done stops the probe before it spawns. A caller whose
// own work has been abandoned — an HTTP client that hung up, a command that was
// interrupted — otherwise leaves a blocking subprocess with no way out, and one
// that retries accumulates them. Cancellation reads as "not reachable", the
// same fail-closed direction every other git failure takes: the answer is not
// that the commit is absent but that the question went unanswered, and under
// enforcement a close that could not be judged is refused rather than accepted.
func CommitReachableOnBranchContext(ctx context.Context, repoDir, commit, branch string) bool {
	if strings.TrimSpace(repoDir) == "" || commit == "" || branch == "" {
		return false
	}
	if strings.HasPrefix(commit, "-") || strings.HasPrefix(branch, "-") {
		return false
	}
	return CommitReachableOnEitherRef(branch,
		func(candidate string) bool {
			return localGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", candidate).Run() == nil
		},
		func(ref string) bool {
			return localGit(ctx, repoDir, "merge-base", "--is-ancestor", commit, ref).Run() == nil
		})
}
