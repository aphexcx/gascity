---
title: Run a Scratch City
description: Start a throwaway or rehearsal city beside a live one without sharing its tmux socket or its supervisor.
---

A clean environment and a temporary folder do not separate a scratch city from
a live one, because neither covers the tmux socket. Before the first start, set
`[session] socket` and give the city a name of its own. Left unset, the name
comes from the city's folder and the socket from the name, so a scratch city in
a folder called `city` lands on the tmux server of any other city called `city`.

```toml
# city.toml of the scratch city
[workspace]
name = "trial-4711"

[session]
socket = "trial-4711"
```

## What a scratch city shares until you separate it

| Shared | Set | Without it |
|---|---|---|
| tmux server | `[session] socket` in `city.toml` | the socket is the city's name |
| City name | `gc init --name`, or `[workspace] name` | the name is the folder's |
| Supervisor, city registry, machine settings | `GC_HOME` | `~/.gc`, the one your live cities use |
| Supervisor API port | `[supervisor] port`, or `legacy_tcp_listener = false`, in `$GC_HOME/supervisor.toml` | the port of the live supervisor |

## Start it

```bash
export GC_HOME=/tmp/trial-4711/home
mkdir -p "$GC_HOME"

# No TCP port: the live supervisor has it.
printf '[supervisor]\nlegacy_tcp_listener = false\n' > "$GC_HOME/supervisor.toml"

gc init --name trial-4711 --no-start /tmp/trial-4711/city

# Add [session] socket to city.toml, then read both values back.
grep -n 'trial-4711' /tmp/trial-4711/city/city.toml /tmp/trial-4711/city/.gc/site.toml

# The socket must hold no session yet.
tmux -L trial-4711 list-sessions     # want: no server running, or no such file

gc start /tmp/trial-4711/city
```

## When the start is refused

`gc start`, `gc register`, `gc init`, and `gc supervisor run` refuse to start a
city on a socket another city is using:

```text
tmux socket "city" is in use by the city at /tmp/demo/city; give this city a socket of its own: set [session] socket in /tmp/trial/city/city.toml
```

Set a socket nothing else uses and start again. The refusal also holds while
the other city's supervisor is down, as long as its sessions, or the tmux server
it marked as its own, are still there: that city needs its socket back when it
restarts. The city that marked the server is not refused for another city's
leftover session. On a server without a mark, one an older `gc` started, a city
with sessions there is refused only while the other city is running.

A city lists, adopts, and stops only the sessions it started. A session on its
socket that belongs to another city, or that carries no owner, is named once in
the supervisor log and left alone, and the tmux server stays up as long as such
a session is on it.

<Warning>
Every `gc` on the machine needs this check. An older `gc` adopts and stops every
session on its socket, so never start a scratch city with one until its socket
and name are set.
</Warning>

## Remove it

Stop the city and remove its service while its folders still exist, with the
same `GC_HOME`:

```bash
gc unregister /tmp/trial-4711/city
gc supervisor uninstall
```

A scratch `GC_HOME` that is deleted first leaves its launchd or systemd service
file behind. `gc` names such a file the next time it installs a service, with
the commands that remove it, and never removes it itself: the file belongs to
another `GC_HOME`, and a missing folder does not prove that its supervisor is
gone.
