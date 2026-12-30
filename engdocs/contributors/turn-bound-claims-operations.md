# Turn-bound claims — operator notes

`gc hook --claim` refuses to mint a claim that no agent turn will consume. This
page covers the two knobs and the two failure shapes an operator sees as a
result. Background and rationale: ga-fylee.

## The fences, in one paragraph

A claim is refused outright when the invocation looks like a provider callback
rather than a turn (F-A), or when the invocation has outlived its claim window
(F-B). A claim that is won but cannot be delivered — the provider closed the
tool pipe, or the compare-and-swap landed after the window closed — is released
again and reported as `bead.claim_released` (F-C). A session that acknowledges
drain gives back any `in_progress` claim it is still holding (F-D).

## `GC_HOOK_CLAIM_WINDOW` — the one tuning knob

Default **2m40s**: one full work-query budget (150s) plus one store command
(10s). It bounds the time from `gc hook --claim` starting to a claim mutation
being allowed to run. Past it the command exits 1, emits
`execution.claim_window_expired`, and deliberately writes **no drain record** —
a spent window is a dead invocation, not an idle store.

### The claim's reserve

The work query runs in the agent's own store first and then in the other stores,
up to eight at a time, so on a loaded host an honest turn's discovery alone can
outlast the window. The claim therefore keeps **40s** of its own, counted from
the moment the query answers: room for the look at the one ticket, the claim write
and the canonical readback at 10s each, and one command more for the reads before
them. The reserve applies only while the process that ran the command still
exists. An orphaned tool call, whose parent is gone, gets the window and nothing
more.

A claim that lands late on a session that is still alive is not parked: the next
`gc hook --claim` of that session is served its own `in_progress` work first.

The window needs no tuning for a slow store any more. Read
`execution.claim_window_expired` this way: `parent_alive=false` means the claimer
was orphaned by a dead provider tool call, which is the fence working as
intended; `parent_alive=true` means the claim itself, not the search before it,
took longer than the reserve, so look at the store.

### When the store fails the claim

A claim that fails on the store (a timeout, contention) leaves the work open and
routed, so the command exits 1 with no drain record and no drain-ack, and says to
run it again. `action=drain reason=claims_errored` is left for work that no store
in the session's reach can resolve, which a retry would not change.

### When bd fails inside the search

The generated work query of a city without a federated store runs a row of `bd`
commands and goes on past one that fails. When it then finds nothing, it exits
**75** and names the unread tiers on stderr
(`gc work query: found nothing, and bd failed for: in-progress`). A ticket that
it does find is served all the same.

For the agent's own store, `gc hook` tries once more after 5 seconds, before
another store's ticket is taken. When that try fails too and no store has work,
the session drains as over an empty store, with a warning on stderr and a
`session.work_query_failed` event that names the tiers. It must be able to: some
stores fail this way every time, because `bd` finds no database in that
directory, its server is gone, the store awaits `bd migrate schema`, or `bd` is
missing or too old for one of the query's flags. So a pool whose sessions keep
draining with that event has a store to repair, not an empty queue.

`gc convoy control --serve` counts exit 75 as a passing fault and keeps sweeping.

## Failure shape: a leaked marker fences the whole fleet

F-A keys on environment markers gc sets on its own callback lanes:
`GC_HOOK_CALLBACK_LANE`, `GC_MANAGED_SESSION_HOOK`, `GC_HOOK_EVENT_NAME`. They
are per-command prefixes on those lanes and are never part of a turn's
environment.

If an operator exports any of them **fleet-wide** — a shell profile, a systemd
unit, a container env — every claim in every session is refused. The symptom is
distinctive and easy to misread: workers exit **0**, report a clean drain with
`reason=non_turn_context`, and simply never pick up work. It looks like an idle
city, not a broken one.

The refusal names the offending variable on stderr:

```
gc hook --claim: refusing to claim from a non-turn context (GC_HOOK_EVENT_NAME
is set); a provider callback's result reaches no agent turn, so a claim minted
here would be parked the instant it is won
```

So the diagnosis is `env | grep -E 'GC_HOOK_CALLBACK_LANE|GC_MANAGED_SESSION_HOOK|GC_HOOK_EVENT_NAME'`
inside a stuck worker's session. Unset it there; do not add exceptions to the
fence.

## Failure shape: a released claim after a started step

`bead.claim_released` on a bead that already has `execution.step_started` is a
**compensation pair**, not a step that ran. The claim path stamps the step at
claim time and only then discovers it cannot deliver the result. Read the pair
as "no attempt happened". Anything consuming the execution event stream must
not leave such a step in flight waiting for a `execution.step_completed` that
is never coming.

## What is NOT fenced, on purpose

- **Adoption** of work the session already holds. It mints no new obligation,
  and a re-woken holder must still be able to resume.
- **`gc agent script`** deterministic executors. They claim through the raw `bd`
  binary and execute in the same process, so they have no turn to outlive.
- **`gc bd update --claim`.** Worker-pull, and no shipped prompt uses it to
  acquire work; a test pins that so it cannot silently become load-bearing
  while unfenced.

## Releasing retired and orphaned assignments

The retired-session and orphaned-pool release paths honor
`[beads].conditional_writes` (not `[beads].guarded_release`). With `auto` or
`require` on a capable store, and a release snapshot that carries a revision,
assignment release and affinity cleanup use one update guarded by that
revision. Fallback routing and detached-probe cleanup, when applicable, are
part of that same write. Such a snapshot cannot release a newer claim, even if
the assignee name has been reused. A city already running `auto` adopts this
release on upgrade. Setting `off` returns these paths to the legacy release,
along with every other conditional write.

A revision conflict leaves the assignment unchanged and is reported to the
caller. It must not count as a completed release: the same session may still
hold the work. The next tick must make a new liveness decision; the old decision
is not retried with a fresh revision. Backend failures are reported without an
unconditional retry. `require` also refuses an unsupported store. `auto`
degrades to the legacy release on an unsupported store and emits
`beads.conditional_writes.degraded` once per store, and `off` keeps the legacy
release.

Release snapshots come from a `List`, and native-store list rows (and a
CachingStore's copies of them) carry the row version, so on a native store
these releases take the guard. The guard cannot tell a newer claim from any
other write, so a status, assignee or metadata write after the `List` is a
conflict too: the retirement sweep counts the item as a failed release, the
orphan sweep skips it, and the work stays where it is until a later sweep
decides again from a fresh snapshot.

The legacy paths fence on the snapshot's status and assignee, not its
revision, so they cannot tell a newer claim under a reused assignee name from
the old one. Under `auto` and `require` they also release every snapshot that
carries no revision, such as a row not rewritten since its store began
recording revisions; for those the reused-assignee guarantee does not hold.
Reassigning a retired session's work to its successor always uses the legacy
fence. On a split city, so does releasing work held in a relocated class store,
whether by the controller or by a one-shot CLI command such as
`gc session close`, even under `require`, with no refusal and no
`beads.conditional_writes.degraded` event. The binding's engine is opened
without the configured conditional-writes mode, and the CLI's event-emitting
wrapper around it does not pass one through either. Backporting main's fixes
(#6917, #7194) is tracked in ga-bvvooj.

This guards the write, not the decision that an owner is dead. A session absent
from one city's local session store may still be alive in another city. Shared
work stores need authoritative cross-city liveness before orphan release is
safe.
