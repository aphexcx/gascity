---
title: Reconciler Debugging
description: How to use gc trace when the session reconciler behaves unexpectedly.
---

## When To Use This

Use this workflow when the session reconciler does something unexpected:

- a template does not start when you expect it to
- a session drains, restarts, or quarantines unexpectedly
- a config change appears to be ignored
- acceptance or integration tests fail in controller or lifecycle paths

The trace stream is persisted locally under `.gc/runtime/session-reconciler-trace/`.
It grows without a bound by default. With `GC_TRACE_RETENTION_APPLY=1` and a
receipt folder in `GC_RETENTION_RECEIPTS`, the controller keeps the newest 200 MB
of it, and nothing older than seven days. Save the records of an incident before
they age out.

For a supervisor that runs as a service, set both variables and name them in
`GC_SUPERVISOR_ENV`. Do this in every shell that runs `gc supervisor install`,
`gc start` or `gc register`: each writes the service file again from its own
environment, and without them the trace grows without a bound again.

If you see `gc convoy control --serve` warning about a legacy control-dispatcher
trace path at `${GC_CITY}/control-dispatcher-trace.log`, treat it as a rollout
action item, not just a symptom: any long-lived control-dispatcher session that
still carries that baked-in `GC_WORKFLOW_TRACE` must be restarted or recycled
after the upgrade so it picks up the watcher-safe default under
`.gc/runtime/control-dispatcher-trace.log`.

The control-dispatcher trace records wakes, dispatches, errors and state
transitions. The lines that only describe the loop idling (`serve wait` and
`serve idle-exit` after a sweep that found nothing, `serve wake-sweep`, and the
`serve ignore-*` lines for events it did not wake for) are written only when the
dispatcher's session has `GC_WORKFLOW_TRACE_VERBOSE=1`. A rig's dispatcher wakes
only for bead events of the ledgers it reads (its own store and the graph
binding); the `serve wake-scope` line it writes at start names the id prefixes
it wakes for, or says `unscoped` when it wakes for every bead event.
The city dispatcher uses the same wake scope whether you reach the city
directory directly or through a symbolic link.
If a rig adopts a prefix that `--follow` marked as foreign at startup, its
bead events won't wake the dispatcher until it restarts, but the periodic
sweep still finds the work within five seconds.

A serving dispatcher reads the city config once, and again only when a file it
came from changes, appears or goes away (city.toml, the city's pack.toml and
fragments, an imported pack's pack.toml, the pack.toml in a rig's root,
packs.lock or `.gc/site.toml`). A change is any new size, modification time,
change time, device or inode, or symlink target. It also reads the config again
on the next drain when a file changed during the load or within a second before
it, or could not be stat'ed. A config that fails to load is written once as
`serve config-load-error`, and the dispatcher keeps the config it had. A file
it cannot stat is written once as `serve config-stat-error`. Its ready queue
answers from a snapshot that it reads again after each cycle that dispatched a
bead, after each bead event that woke it, and once the snapshot is 3 s old, so
every sweep at the 5 s backoff cap reads the ledgers.

## Fast Incident Workflow

From the city root, start detail tracing on the exact normalized template:

```bash
gc trace start --template repo/polecat --for 20m
```

Arm the template even when you only suspect a pool is sitting correctly idle:
the `pool_desired.compute` / `no_demand` / `skipped` decision — the positive
evidence that the reconciler reached that template and found nothing to do — is
detail-tier, so it reaches the persisted trace only once the template is armed.

If you want live visibility while reproducing:

```bash
gc trace tail --template repo/polecat --since 5m
```

After the bug happens, collect the high-signal summary first:

```bash
gc trace status
gc trace reasons --template repo/polecat --since 20m
gc trace show --template repo/polecat --since 20m --type cycle_result --json
```

From the suspicious `cycle_result`, grab the `tick_id`, then dump the full cycle and the full time window:

```bash
gc trace cycle --tick <tick_id> > /tmp/polecat-cycle.json
gc trace show --template repo/polecat --since 20m --json > /tmp/polecat-trace.json
```

When you are done:

```bash
gc trace stop --template repo/polecat
```

## What To Send An Agent

Point the next agent at these artifacts:

- city path
- exact normalized template, for example `repo/polecat`
- what you expected and what actually happened
- approximate UTC time window
- `gc trace reasons --template <template> --since <window>`
- `/tmp/<template>-trace.json` from `gc trace show ... --json`
- suspicious `tick_id`
- `/tmp/<template>-cycle.json` from `gc trace cycle --tick ...`
- controller stdout or stderr for the same window
- `.gc/events.jsonl` for the same window
- anything under `.gc/runtime/session-reconciler-trace/quarantine/` if it exists

If a real session existed and the bug crossed into runtime behavior, also include the relevant session or provider logs.

Drain-ack stop completion is event-first: newer controllers record
`SessionStopped` with message `drain acknowledged by agent` instead of relying
on the old `Stopped drain-acked session` stdout line. Use `.gc/events.jsonl`
and the trace `operation` records as the durable signal, with stdout/stderr as
supporting diagnostics only.

## Rig-Scoped Convergence Rollback

Before rolling back a release that has created rig-scoped convergence loops,
stop active loops in each affected rig:

```bash
gc --rig <rig-name> converge list
gc --rig <rig-name> converge stop <bead-id>
```

Older controllers only watch the city/HQ convergence store. If rollback happens
with active rig-scoped convergence beads still present, those loops become
crash-orphans until a controller with rig-scoped convergence support runs again.

## How To Read The Trace

These record types are usually the fastest path to the bug:

- `cycle_result`: per-tick rollup, dropped records, reason and outcome counts
- `template_tick_summary`: why a template did or did not produce work
- `template_config_snapshot`: effective config and provenance for the tick
- `decision`: branch choices inside the reconciler
- `operation`: scale check, start, interrupt, and drain boundary calls
- `mutation`: bead or runtime writes that actually landed

## Acceptance And Integration Failures

For acceptance or integration failures, keep baseline tracing as-is and collect trace artifacts on failure. Prefer template-scoped detail tracing only for tests that intentionally exercise reconciler or lifecycle behavior.

On failure, collect at least:

```bash
gc trace status
gc trace reasons --since 15m
gc trace show --since 15m --type cycle_result --json
gc trace show --since 15m --json
```

For tests that know the target template ahead of time, arm tracing in setup:

```bash
gc trace start --template repo/polecat --for 15m
```

Then dump the template-scoped window on failure:

```bash
gc trace show --template repo/polecat --since 15m --json
```
