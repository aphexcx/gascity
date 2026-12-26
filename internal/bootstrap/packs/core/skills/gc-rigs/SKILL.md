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

`gc bd` answers from one store per command. The first match picks it:

1. `--rig <rig-name>`: that rig's store.
2. `--city <city-path>`: the city (HQ) store.
3. The ID of an existing bead as an argument of its own, as in `show <id>` or
   `--parent <id>` (not `--parent=<id>`): the store that holds it.
4. `-C <dir>` or `--directory <dir>`, with the directory in a rig: that rig's
   store.
5. `GC_RIG`, which every rig agent has set: that rig's store. A name that is no
   rig of this city is skipped with a warning.
6. The current directory, when it is in a rig: that rig's store.
7. The city (HQ) store.

A directory is in a rig when it lies under the rig's path, or under the city in
a tree whose `.beads/redirect` names the rig's `.beads`. Any other worktree of
the rig does not count.

So in a rig agent a bare `gc bd create "title"` lands in the agent's own rig,
whatever the current directory is. Without `GC_RIG`, the same command in such a
worktree lands in the city store. Pass `--rig` or `--city` when the store
matters. Use `gc rig list` to find configured rig names and paths.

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
