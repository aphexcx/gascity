---
name: gc-rigs
description: Managing rigs — add, list, status, suspend, resume
---

# Rig Management

A rig is a project directory registered with the city. Agents can be
scoped to rigs via the `dir` field.

## Beads

Each rig has its own `.beads/` database with a unique prefix (e.g.
`hw-` for hello-world). To create or query beads for a rig, route through
Gas City with the rig's configured name:

```
gc bd create "title" --rig <rig-name>   # Create in rig's database
gc bd list --rig <rig-name>             # List rig's beads
```

This order picks the store `gc bd` works from. The first match wins:

1. `--rig <rig-name>`: that rig's store.
2. `--city <city-path>`: the city (HQ) store.
3. The ID of an existing bead as an argument of its own, as in `show <id>`,
   `--parent <id>` or `--assignee <id>` (not `--parent=<id>`): the store that
   holds it. With beads of several stores in one command, the city's bead is
   found first, whatever the order of the words.
4. `-C <dir>` or `--directory <dir>`, with the directory in a rig: that rig's
   store. If a store nested in the rig is nearer to the directory, bd opens that
   one instead.
5. `GC_RIG`, when it is set: that rig's store. A name that is no rig of this
   city is skipped with a warning.
6. The current directory, when it is in a rig: that rig's store.
7. The city (HQ) store.

A session's ID is a bead of the city. So a command that names a rig's bead and,
behind `--assignee`, a session's ID works from the city store: a write says that
the bead is not found, and a list comes back empty. Pin such a command to the
rig:

```
gc bd update <rig-bead> --assignee <session-id> --rig <rig-name>
gc bd list --assignee <session-id> --rig <rig-name>
```

One exception to `--rig`: a city can keep a class of beads, such as sessions or
messages, in a store of its own (a `[storage]` binding). That store answers a
command on the ID of such a bead, and refuses it with `--rig`. Leave `--rig` out
there.

bd's own selectors (`-C`, `--directory`, `--db`, `--repo`, `--global`) are passed
on to bd and can still open another store, such as one nested in the rig's
folder. Do not join them to `--rig` or `--city`.

A directory is in a rig when it lies under the rig's path, or under the city in
a tree whose `.beads/redirect` names the rig's `.beads`. Any other worktree of
the rig does not count.

The controller sets `GC_RIG` for the rig agents it starts, so their bare
`gc bd create "title"` lands in their own rig, whatever the current directory is.
A session started directly, with no controller running, may not have `GC_RIG`.
Without it, the same command in a worktree that does not count lands in the city
store. Pass `--rig` when you create work for a rig, and `--city` when you mean
the city store. Use `gc rig list` to find configured rig names and paths.

## Convention

Put a new rig at `<city-root>/rigs/<rig-name>` and say so, unless the user names
another path. Do not choose the city root or a sibling of the city directory
yourself.

## Adding and listing

```
gc rig add <path>                      # Register a directory as a rig
gc rig list                            # List all registered rigs
```

## Status and inspection

```
gc rig status <name>                   # Show rig status, agents, health
gc status                              # City-wide overview (includes rigs)
```

## Suspending and resuming

```
gc rig suspend <name>                  # Suspend rig (all its agents stop)
gc rig resume <name>                   # Resume a suspended rig
```

## Restarting

```
gc rig restart <name>                  # Restart all agents in a rig
gc restart                             # Restart entire city
```
