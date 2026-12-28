---
name: gc-work
description: Finding, creating, claiming, and closing work items (beads)
---

# Work Items (Beads)

Everything in Gas City is a bead — tasks, messages, molecules, convoys.
The `gc bd` CLI is the primary interface for bead CRUD.

## Rig-scoped beads

Each rig has its own `.beads/` database with its own ID prefix (e.g.
`fe-` for frontend, `be-` for beads). **A bead must live in the
same database as the agent that will work on it.** When you sling a bead
to a rig-scoped agent, sling operates on the agent's rig database — so
the bead must already exist there. The bead ID prefix tells you which
rig it belongs to.

Use `gc rig list` to see rig names, paths, and prefixes.

Every `gc bd` command works from the first store that matches: the rig given
with `--rig`, the city (HQ) store with `--city`, the store that holds a bead ID
given as an argument (`--parent <id>` and `--assignee <id>` count, and the city's
bead is found first), the rig that `-C <dir>` is in, the rig named by `GC_RIG`
when it is set, the rig the current directory is in, the city store. bd's own
selectors, `-C` among them, can still open another store. The `gc-rigs` skill
lists them and says when a directory is in a rig.

A session's ID is a bead of the city, so `--assignee <session-id>` sends a command
to the city store, where a rig's bead is not found and a list is empty. Pin such a
command with `--rig <rig-name>`. The one exception: a city can keep a class of
beads, such as sessions or messages, in a store of its own (a `[storage]`
binding). That store answers a command on the ID of such a bead and refuses it
with `--rig`.

The controller sets `GC_RIG` for the rig agents it starts, so their bare
`gc bd create` lands in their own rig, whatever the current directory is. A
session started directly, with no controller running, may not have `GC_RIG`. Pass
`--rig` when you create work for a rig.

## Creating work

**Use `--rig` to create beads in the right database.** If the work will
be dispatched to a rig-scoped agent, create the bead in that agent's rig:

```
gc bd create "title" --rig frontend         # Create in frontend's db (fe- prefix)
gc bd create "title" --rig beads            # Create in beads db (be- prefix)
gc bd create "title"                        # Create in the store the order above gives
gc bd create "title" -t bug                 # Create with type
gc bd create "title" --label priority=high  # Create with labels
gc bd create "title" --no-owner-label       # Federated city: skip the owner:<identity> stamp
```

On a city whose `city.toml` sets `[federation] identity = "<name>"` (a bead
store shared with other cities), every bead `gc bd create` makes — city scope
and every rig scope — is labeled `owner:<name>` right after bd creates it, and
each federated city's claim path refuses beads owned by another city. Pass
your own `owner:` label to create a bead for another city on purpose; a child
created `--parent` another city's bead keeps that city's owner (it stays in
its parent's lane); `--no-owner-label` leaves one bead unlabeled (claimable by
anyone). `gc maintenance owner-backfill` labels legacy beads (dry run by
default; `--apply` to write).

## Finding work

```
gc bd list                                # List beads in the store the order above gives
gc bd list --rig <rigname>                # List beads in a specific rig
gc bd ready                               # List beads available for claiming
gc bd ready --label role:worker           # Filter by label
gc bd show <id>                           # Show bead details
gc ready                                  # Same frontier, federated over every store the city uses
gc ready --label owner:<identity>         # One city's lane of a shared (federated) store
gc ready --exclude-label owner:<other>    # Everything but another city's lane
```

On a city that serves a coordination class from its own `[storage]` binding,
`gc bd ready` (and `gc bd list --ready`) is refused with exit 1: it reads one
ledger and the city's ready set spans more than one. Use `gc ready` there. It
takes `--assignee`, `--unassigned`, `--metadata-field`, `--label`,
`--exclude-type`, `--exclude-label`, `--sort`, `--limit`, `--include-ephemeral`,
`--status` and `--json` — not the label-any, parent, type or priority selectors
`gc bd ready` forwards.

## Claiming and updating

```
gc bd update <id> --claim                 # Claim a bead (sets assignee + in_progress) — races in a multi-agent city; prefer `gc hook --claim` there
gc bd update <id> --status in_progress    # Update status
gc bd update <id> --add-label <key>=<value>  # Add/update labels
gc bd update <id> --append-notes "progress..."  # Append a note (does not replace existing notes)
```

## Closing work

```
gc bd close <id>                          # Close a completed bead
gc bd close <id> --reason "done"          # Close with reason
```

## Hooks

```
gc hook [agent]                        # Show routed work for an agent (defaults to $GC_AGENT)
gc hook --claim                        # Atomically claim one routed work item onto this agent's hook
```
