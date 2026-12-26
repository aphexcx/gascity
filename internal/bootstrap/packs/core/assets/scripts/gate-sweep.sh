#!/usr/bin/env bash
# gate-sweep — evaluate and close pending gates.
#
# Runs as an exec order (no LLM, no agent, no wisp). bd dispatches per
# type. A failing gh gate check never fails the run: bd shells out to
# `gh` for gh:run / gh:pr gates, and fresh cities without `gh auth` would
# otherwise fail this order on every 30s cooldown. The run's combined output
# reaches the controller log only on non-zero exit (see the `if err != nil`
# branch of `dispatchOne` in cmd/gc/order_dispatch.go), so a gh check that
# fails alone is not logged — diagnose with `gc order run gate-sweep`, which
# prints the output of every run.
#
# Timer-gate evaluation is local-only (no `gh` shell-out, no auth
# requirement) so its failures propagate to the controller log. Tolerating
# them would silently mask real bd regressions in timer-gate evaluation —
# see #1734 for the rationale.
#
# Bead-type gates are skipped: in beads v1.0.2, checkBeadGate is
# hard-coded to fail because cross-rig routing was removed upstream.
# Restore `gc bd gate check --type=bead --escalate` when beads adds it back.
#
# Gates live in every bead store, so the sweep checks the timers of the city
# store and then of each rig store core_rig_names (scope_bd.sh) lists. GitHub
# gates it checks in the city store only: bd asks GitHub once per open gate on
# every pass, so 30 gates in the rigs would cost 3,600 calls an hour of the
# 5,000 GitHub allows an account. A rig's GitHub gates are counted, which asks
# GitHub nothing, and left to the gascity pack's wait-sweep order, which ends
# the gh:pr gate that an open bead names in wait.gate. The hq pseudo-rig is the
# city store, and suspended rigs are left out: their expired timers resolve on
# the first sweep after resume. Scopes on one database of one Dolt server (a
# rig bound to the city store) are swept once, by the first of them. A shared
# database name alone does not make them one, because servers on two endpoints
# may both use it: the server has to give itself the same name too (scope_bd.sh).
# A store whose server is not known, such as an embedded one, is always swept: a
# gate counted twice does less harm than a timer that never ends.
#
# A timer check that fails in one store is reported on stderr naming the store;
# that store's gh gates and the other stores still get their turn, and the run
# exits non-zero with a last stderr line naming every failed store. A store gc
# will not scope for bd is skipped with a notice and does not fail the run. A
# run that cannot list the rigs (gc rig list fails, or jq is missing) fails
# after the city store is swept.
#
# Time: each store has GC_GATE_SWEEP_STORE_TIMEOUT_SECS (default 30) to answer
# the database probe and its timer check. One that does not is ended, named as
# a failed store and asked nothing more this run. Every store's timers are
# checked before any gh gate, so GitHub cannot hold up a timer; the city's gh
# check then has twice that time, because bd asks GitHub about one gate after
# the other and closes none before it has asked about all. A gh check that is
# ended, or that the run had no time for, does not fail the run but is
# declared as a partial outcome (order.skipped). The run starts nothing after
# GC_GATE_SWEEP_RUN_BUDGET_SECS (default 240, under the 300s order timeout,
# whose kill would lose the report) and names what it did not get to.
#
# The last stdout line says how many open timer and gh gates the sweep saw in
# each store, or why it saw none.
#
# Cost: one `gc rig list --json` (parsed with jq) on every run, even in a city
# with no rigs, plus three `gc bd` calls per swept store (the database probe,
# the timer check, then the city's gh check or a rig's gate listing). On the
# local fallback route the rig listing probes each rig's running status, which
# this script does not use. On its 30s cooldown the order touches every
# non-suspended store more often than a proxied scope's idle timeout, against
# the backstop invariant in engdocs/design/beads-proxied-local-default.md;
# activity-gated backstops are Pillar 3 of
# engdocs/design/idle-controller-call-rate.md.
# shellcheck disable=SC2329 # run_job and the traps call functions by name
set -euo pipefail

# Trace bd invocations to $GC_BD_TRACE when set (no-op otherwise).
__SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/_bd_trace.sh" "gate-sweep"

CITY="${GC_CITY_PATH:-${GC_CITY:-.}}"
# CITY_ABS is read by scope_bd.sh.
# shellcheck disable=SC2034
CITY_ABS="$(cd "$CITY" 2>/dev/null && pwd -P || printf '%s\n' "$CITY")"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/scope_bd.sh"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/order_outcome.sh"

STORE_TIMEOUT_SECS="${GC_GATE_SWEEP_STORE_TIMEOUT_SECS:-30}"
case "$STORE_TIMEOUT_SECS" in '' | *[!0-9]* | 0*) STORE_TIMEOUT_SECS=30 ;; esac
RUN_BUDGET_SECS="${GC_GATE_SWEEP_RUN_BUDGET_SECS:-240}"
case "$RUN_BUDGET_SECS" in '' | *[!0-9]* | 0*) RUN_BUDGET_SECS=240 ;; esac

FAILED_SCOPES=""
SWEPT_STORES=" "
# TIMER_ROWS holds one "<gh?>|<scope label>|<timer result>" line per store in
# sweep order; gh? is 1 when the store's gh gates are still to be checked or
# counted.
TIMER_ROWS=""
# WORK_DIR holds what a job writes, so a job that is ended leaves nothing
# behind: RESULT, the file it hands its result back in, and the file
# scope_resolve_db keeps bd's stderr in. JOB is the running job.
WORK_DIR="$(mktemp -d)"
RESULT="$WORK_DIR/result"
# shellcheck disable=SC2034
SCOPE_ERR_FILE="$WORK_DIR/probe-stderr"
JOB=""
WATCHDOG=""

# end_job ends the running job, so a sweep the controller stops leaves none.
# CONT lets a stopped job take the TERM. Left stopped, it would get a HUP from
# the kernel when the sweep exits, and a command substitution in bash passes a
# HUP on to the process group the sweep was started in.
end_job() {
    [ -z "$WATCHDOG" ] || kill -KILL -- "-$WATCHDOG" 2>/dev/null || true
    [ -z "$JOB" ] || kill -TERM -- "-$JOB" 2>/dev/null || true
    [ -z "$JOB" ] || kill -CONT -- "-$JOB" 2>/dev/null || true
}
trap 'end_job; rm -rf "$WORK_DIR"' EXIT
trap 'exit 143' HUP INT TERM

# take_time sets JOB_SECS to <secs>, or to what is left of the run's budget
# when that is less. It fails when nothing is left.
take_time() {
    local left=$((RUN_BUDGET_SECS - SECONDS))
    JOB_SECS="$1"
    [ "$JOB_SECS" -le "$left" ] || JOB_SECS="$left"
    [ "$JOB_SECS" -gt 0 ]
}

# run_job runs a function as a job with JOB_SECS to finish and returns its
# status, which is above 128 when the time ran out. The job has a process
# group of its own (set -m) and the whole group is ended: bd is a child of gc
# and holds the job's output open, so ending gc alone, as some timeout(1)
# commands do, would leave the sweep waiting for bd. TERM comes first and KILL
# two seconds later, from the watchdog while the job itself still stands (a
# job that read the terminal is stopped and takes no TERM) and from here for
# what is left of its group.
run_job() {
    local rc=0
    : >"$RESULT"
    set -m
    "$@" </dev/null &
    JOB=$!
    { sleep "$JOB_SECS" && kill -TERM -- "-$JOB" && sleep 2 && kill -KILL -- "-$JOB"; } </dev/null >/dev/null 2>&1 &
    WATCHDOG=$!
    set +m
    # Without this the shell reports the watchdog's end on stderr.
    disown "$WATCHDOG"
    wait "$JOB" 2>/dev/null || rc=$?
    kill -KILL -- "-$WATCHDOG" 2>/dev/null || true
    WATCHDOG=""
    if [ "$rc" -gt 128 ] && kill -0 -- "-$JOB" 2>/dev/null; then
        sleep 2
        kill -KILL -- "-$JOB" 2>/dev/null || true
    fi
    JOB=""
    return "$rc"
}

# check_gates <timer|gh> checks the current scope's gates of one kind, prints
# bd's report and sets SEEN to how many bd saw, e.g. "2 timer" or, when bd
# failed, "2 timer (exit 1)" or "timer unknown (exit 1)". It returns bd's
# status. --limit 0: bd otherwise lists 100 open gates of every kind and only
# then selects the kind, so human gates could hide a timer from the sweep.
check_gates() {
    local kind="$1"
    local rc=0
    local out
    local count
    out=$(scope_bd gate check --type="$kind" --escalate --limit 0) || rc=$?
    [ -z "$out" ] || printf '%s\n' "$out"
    case "$out" in
        *"No open gates"*) count=0 ;;
        *) count=$(printf '%s\n' "$out" | sed -n 's/^Checked \([0-9][0-9]*\) gates: .*/\1/p') ;;
    esac
    SEEN="${count:+$count }$kind"
    [ -n "$count" ] || SEEN="$kind unknown"
    [ "$rc" -eq 0 ] || SEEN="$SEEN (exit $rc)"
    return "$rc"
}

# add_row <gh?> <timer result> records the current scope's timer result.
add_row() {
    TIMER_ROWS="$TIMER_ROWS$1|$SCOPE_LABEL|$2"$'\n'
}

# timer_job checks the timer gates of the current scope and writes
# "<state>|<timer result>|<store>" to RESULT; state is ok, failed or skip, and
# store is the scope's database and server, or empty when they are not known.
# It first asks bd for them, and a store already swept this run is not swept
# again, so the report counts no gate twice.
#
# A store gc will not point bd at (a non-bd beads provider, or a rig with no
# path binding on this site) holds no bd gates, so it is named as skipped rather
# than failed. Any other failed probe leaves the store unknown (bd serves `sql`
# against a Dolt server, not an embedded store, and the store may be
# unreachable), and it is swept anyway: its gate checks say whether bd can
# reach it.
timer_job() {
    local rc=0
    local store=""
    if scope_resolve_db endpoint; then
        if [ -n "$SCOPE_ENDPOINT" ]; then
            store="$SCOPE_DB,$SCOPE_ENDPOINT"
            case "$SWEPT_STORES" in
                *" $store "*)
                    echo "skip|shares a store named before it|" >"$RESULT"
                    return 0
                    ;;
            esac
        fi
    elif [ "$SCOPE_NOT_BD" -eq 1 ]; then
        echo "gate-sweep: $SCOPE_LABEL is not a bd bead store; no gates to check there"
        echo "skip|not a bd store|" >"$RESULT"
        return 0
    else
        case "$SCOPE_LAST_ERROR" in
            *"is declared but has no path binding"*)
                echo "gate-sweep: $SCOPE_LABEL has no path binding on this site; no gates to check there"
                echo "skip|no path binding|" >"$RESULT"
                return 0
                ;;
        esac
    fi
    check_gates timer || rc=$?
    if [ "$rc" -eq 0 ]; then
        echo "ok|$SEEN|$store" >"$RESULT"
        return 0
    fi
    echo "gate-sweep: timer gate check failed in $SCOPE_LABEL (exit $rc)" >&2
    echo "failed|$SEEN|$store" >"$RESULT"
}

# sweep_timers checks the timer gates of the scope scope_select made current.
# bd exits non-zero when a single gate could not be checked or closed, after
# it has applied the others, so a failed timer check is recorded and the
# store's gh gates still get their turn.
sweep_timers() {
    local rc=0
    local state=""
    local seen=""
    local store=""
    if ! take_time "$STORE_TIMEOUT_SECS"; then
        echo "gate-sweep: $SCOPE_LABEL was not reached in the run's ${RUN_BUDGET_SECS}s; its gates were not checked this run" >&2
        FAILED_SCOPES="$FAILED_SCOPES $SCOPE_LABEL"
        add_row 0 "not reached"
        return 0
    fi
    run_job timer_job || rc=$?
    if [ "$rc" -gt 128 ]; then
        echo "gate-sweep: $SCOPE_LABEL gave no answer within ${JOB_SECS}s; its gates were not checked this run" >&2
        FAILED_SCOPES="$FAILED_SCOPES $SCOPE_LABEL"
        add_row 0 "no answer within ${JOB_SECS}s"
        return 0
    fi
    IFS='|' read -r state seen store <"$RESULT" || true
    [ -z "$store" ] || SWEPT_STORES="$SWEPT_STORES$store "
    case "$state" in
        ok) add_row 1 "$seen" ;;
        skip) add_row 0 "$seen" ;;
        *)
            FAILED_SCOPES="$FAILED_SCOPES $SCOPE_LABEL"
            add_row 1 "${seen:-timer unknown (exit $rc)}"
            ;;
    esac
}

# gh_check_job checks the gh gates of the current scope and writes the result
# to RESULT. A failing check is part of the result and never fails the run.
gh_check_job() {
    check_gates gh || true
    echo "$SEEN" >"$RESULT"
}

# gh_count_job counts the open gh gates of the current scope and writes the
# result to RESULT. It asks GitHub nothing, and a listing that fails does not
# fail the run. --limit 0: bd otherwise lists 50 open gates of every kind.
gh_count_job() {
    local count
    count=$(scope_bd gate list --limit 0 --json |
        jq '[(. // [])[] | select((.await_type // "") | startswith("gh:"))] | length') || count=""
    case "$count" in
        '') echo "gh not counted" ;;
        0) echo "0 gh" ;;
        *) echo "$count gh left to wait-sweep" ;;
    esac >"$RESULT"
}

# sweep_gh checks the gh gates of the city store, or counts those of a rig
# store, and sets SEEN to the result.
sweep_gh() {
    local rc=0
    local job=gh_check_job
    local secs=$((STORE_TIMEOUT_SECS * 2))
    local missed="not checked"
    local why="out of time"
    if [ "$SCOPE_KIND" = "rig" ]; then
        job=gh_count_job
        secs="$STORE_TIMEOUT_SECS"
        missed="not counted"
    fi
    if take_time "$secs"; then
        run_job "$job" || rc=$?
        if [ "$rc" -le 128 ]; then
            SEEN="$(cat "$RESULT")"
            return 0
        fi
        why="no answer within ${JOB_SECS}s"
    fi
    SEEN="gh $missed ($why)"
    # A count that is missing leaves no gate unchecked, so it is not declared.
    [ "$SCOPE_KIND" = "city" ] || return 0
    # The declaration needs jq; without it the report still says so.
    ! command -v jq >/dev/null 2>&1 || order_outcome_scope_skipped "$SCOPE_LABEL gh gates" "$why"
}

# rig_list_job writes the names of the active rigs to RESULT.
rig_list_job() {
    core_rig_names active >"$RESULT"
}

# finish checks or counts the gh gates of the stores that answered, prints what
# the sweep saw in each store, then $2 when set, and ends the run with status $1,
# or 1 when a store's timers were not all checked. The controller keeps only
# the tail of a failing run's output, so the failed stores are named again on
# the last stderr line.
finish() {
    local report=""
    local gh
    local label
    local seen
    while IFS='|' read -r gh label seen; do
        [ -n "$label" ] || continue
        if [ "$gh" -eq 1 ]; then
            case "$label" in
                rig:*) scope_select rig "${label#rig:}" ;;
                *) scope_select city ;;
            esac
            sweep_gh
            seen="$seen, $SEEN"
        fi
        report="$report${report:+; }$label: $seen"
    done <<<"$TIMER_ROWS"
    echo "gate-sweep: open gates seen: $report${2:+; $2}"
    if [ -n "$FAILED_SCOPES" ]; then
        echo "gate-sweep: timer gate check failed in:$FAILED_SCOPES" >&2
        exit 1
    fi
    order_outcome_write
    exit "$1"
}

scope_select city
sweep_timers

# The city sweep needs no jq, so jq is checked only once it is swept. A run
# that cannot list the rigs fails rather than quietly narrowing to the city.
if ! command -v jq >/dev/null 2>&1; then
    echo "gate-sweep: jq is required to list rig stores but not found in PATH; rig stores were not checked this run" >&2
    finish 1 "rig stores: not checked"
fi
why=""
if take_time "$STORE_TIMEOUT_SECS"; then
    rc=0
    run_job rig_list_job || rc=$?
    if [ "$rc" -gt 128 ]; then
        why="gave no answer within ${JOB_SECS}s"
    elif [ "$rc" -ne 0 ]; then
        why="failed"
    fi
else
    why="was not asked in the run's ${RUN_BUDGET_SECS}s"
fi
if [ -n "$why" ]; then
    echo "gate-sweep: gc rig list $why; rig stores were not checked this run" >&2
    finish 1 "rig stores: not checked"
fi
RIG_NAMES="$(cat "$RESULT")"
while IFS= read -r rig_name; do
    [ -n "$rig_name" ] || continue
    scope_select rig "$rig_name"
    sweep_timers
done <<<"$RIG_NAMES"

finish 0
