# Bead-close autoclose load: before and after

One load comparison of the controller's `bead.closed` path, run on one Mac on
2026-12-17 against a copy of a city store. "Before" is integration at
`95dd317dc5`. "After" is this branch: the bounded autoclose queue, the
`workflow_id` gate on the `gc.source_bead_id` scan, and the process-tree kill.

## Result

| Over the same 10-minute window, 300 closes, one every 2 s | before | after |
| --- | ---: | ---: |
| bd processes gc started, per second | **5.55** | **4.60** |
| dolt sql-server CPU, average cores | **1.71** | **0.38** |
| dolt sql-server CPU, seconds | 1,025 | 230 |
| `bd list --metadata-field gc.source_bead_id=...` scans | 300 | 15 |
| `bd query ephemeral=true --limit 0` (every live wisp) | 301 | 16 |
| Most bd children of the controller at once (sampled every 100 ms) | 4 | 2 |

The raw captures are not kept in the repository. They live in the city's
records, in `assets/records/gf-gcms-close-autoclose-load/` (`before-r1.json`
and `after-r1.json` for this table). This README is where their numbers are
summarised.

## Round 2 re-run

After the round 2 fixes (exact-id reads through `bd list --id`, an autoclose
queue that never drops a pass), the same comparison ran again on
2026-12-17. "Before" is integration at `95dd317dc5` again. "After" is
`1a3a5af565`. This time each side ran on its own fresh copy of the same
prepared store, so neither run saw the other's 300 closed beads.

| Over the same 10-minute window, 300 closes, one every 2 s | before | after |
| --- | ---: | ---: |
| bd processes gc started, per second | **5.55** | **4.59** |
| dolt sql-server CPU, average cores | **1.74** | **0.38** |
| dolt sql-server CPU, seconds | 1,045 | 227 |
| `bd list` processes (the source-bead scan plus one `list --parent` per close) | 600 | 314 |
| Most bd children of the controller at once (sampled every 100 ms) | 4 | 2 |

Round 2 reproduces round 1 to within 2 percent on every row. The round 2
changes do not move the close path at this rate. The queue went quiet about a
second after the window, far short of the 1,024-pass size where it reports a
backlog, and the exact-id reads serve session lookups, not closes.

One difference in the after run: a single slow `bd show` (4.1 s) made the
driver miss one 2 s tick, so the 300th close started 9 ms after the window
closed. Its 9 bd processes landed in the tail. Counting the window and the
tail together for all 300 closes, before started 3,330 bd processes
(11.1 per close) and used 1,047 dolt CPU seconds. After started 2,760
(9.2 per close) and used 228.

Host load (1-minute average) was 21 at the start of before and 29 at the
start of after, falling to 16 and 13 at their ends. The store and its sizes
match round 1. The raw captures and the exact set-up commands are in the
same records folder: `before-r2.json`, `after-r2.json` and `setup-r2.md`.

A check of the read itself, on a separate copy of the store: `bd list --json
--all --include-infra --include-gates --include-templates --limit 0 --id ...`
was given an open issue, a closed issue, a wisp, a prefix of the open issue's
id, and an id that does not exist. It returned exactly the three rows, in
bd's own order, and nothing for the prefix or the missing id. It did not
create or change `.beads/last-touched`. One `bd show` of the open issue then
wrote that file.

On a bd-backed store one source-bead scan is two bd processes. The first is
`bd list` with a metadata filter over the issue tier. The second is
`bd query ephemeral=true --limit 0`, which returns every live wisp (39,336 here)
for Go to filter. Before, every close ran both. After, only the 15 closes whose
bead carried `workflow_id` ran them. The other 285 closes skipped both.

Dolt's CPU fell by 78 percent. The bd process rate fell less, by 17 percent,
because each close still starts about eight other bd processes. Those are the
same in both runs (see "Not changed" below).

## Method

**The store.** The issue tier is a real store's committed data: 28,707 issues
(19,904 open) and 121,567 labels. It was cloned at depth 1 from that store's
file backup into a scratch directory, and its remote was removed before
anything ran. The clone only read the backup. No live store was opened or
written. Wisps are dolt-ignored tables, so backups do not carry them. bd
recreated the empty wisp tables on first open, and they were filled with
synthetic rows made from the issue rows:

- 39,336 open wisps, typed `message`. A busy city's open wisp tier is mostly
  unread mail.
- 75,492 closed wisps, typed `task`.
- 486,268 wisp labels.

These are the sizes a production city measured on 2026-12-16 (39,276 open
wisps and 72,579 closed). The store was served by its own `dolt sql-server` on
a loopback port, and every process ran with a scrubbed environment naming only
that server.

**The driver.**
[`close_rate_harness_test.go.txt`](close_rate_harness_test.go.txt) is a
build-tagged (`closeload`) test in `cmd/gc`. The same file was compiled against
the base and the head. It:

1. Wraps a `BdStore` on the copy in a primed `CachingStore`, as the supervisor
   does.
2. Creates 300 task beads before the window opens. Every 20th one carries
   `workflow_id`, as a bead with a graph workflow launched from it does.
3. Closes one bead every 2 s through `bd close`, and hands each close to
   `controllerState.applyBeadEventToStores` as a `bead.closed` event. That is
   the code the supervisor runs for every close.

Two things were measured over exactly 300 × 2 s:

- bd processes, counted from gc's own `GC_BD_TRACE` start lines.
- dolt CPU, the `ps` CPU time delta of the scratch `dolt sql-server`.

After the window, the driver waited for 20 s without a new bd process. Neither
run had work still running after the window: before 1 bd process, after 0.

**Host.** The Mac also served its own city throughout, with 1-minute load
averages of 15 to 22 on 32 cores. Before ran 17:35 to 17:47Z, after 17:48 to
17:59Z. Dolt CPU seconds count the server's own work, so host load moves them
far less than it would move wall time.

**Close rate.** One close every 2 s is a busy minute for a city, not its
average. A store that measured 2 to 19 closes per 10 minutes pays the same cost
per close, spread more thinly. On a 4-vCPU host, a scan that took about 1 s on
this Mac takes several, which is where the unbounded fan-out used to pile up.

## Not changed by this branch (the remaining per-close cost)

Each close still starts these bd processes, from wisp and convoy autoclose and
the cache, in both builds:

- 4 × `bd show`
- 2 × `bd dep list --direction=up`
- 1 × `bd query ephemeral=true AND parent=<id>`
- 1 × `bd list --parent <id>`

They are indexed reads, cheap against dolt next to the scan, but they make up
most of the 4.6 bd processes per second that remain. They are the next place to
cut.
