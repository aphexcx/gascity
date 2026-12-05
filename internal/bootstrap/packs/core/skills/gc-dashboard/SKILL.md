---
name: gc-dashboard
description: API server and web dashboard — config, start, monitor
---

# Dashboard

The dashboard is a web UI compiled into the `gc` binary for monitoring
convoys, agents, mail, rigs, sessions, and events in real time.

## Prerequisites

The dashboard's page is served by the machine-wide supervisor. Start it with
`gc supervisor start`. A city run by its own controller, without the
supervisor, has no dashboard.

## Opening the dashboard

`gc dashboard` is for the person at the machine. Run in a terminal, it serves
the dashboard on a local port of its own, prints one address that carries a
one-time token, opens it in the browser, and keeps serving until Ctrl-C. It
passes every request to the supervisor over the supervisor's API socket, so
it works whether or not the supervisor still listens on a TCP port.

```
gc dashboard                          # Serve on a local port and open the browser; Ctrl-C stops it
gc dashboard --no-open                # Serve and print the address without opening a browser
gc dashboard serve                    # A second name for gc dashboard
gc dashboard --api http://host:port   # Pass requests to this API address instead of the supervisor's socket
```

The printed address works once: its token gives the browser a session, and the
next run prints a new address.

**Run by an agent** (no terminal on standard output), `gc dashboard` prints one
line saying to run it in a terminal, and exits; with no supervisor running, or
one to restart, it says what to run instead. It never serves in the
background. To point a person at the dashboard, tell them to run
`gc dashboard` in their own terminal.

## Features

The dashboard provides:

- **Convoys** — progress tracking, tracked issues, create new convoys
- **Crew** — named worker status with activity detection
- **Polecats** — ephemeral worker activity and work status
- **Activity timeline** — categorized event feed with filters
- **Mail** — inbox with threading, compose, and all-traffic view
- **Merge queue** — open PRs with CI and mergeable status
- **Escalations** — priority-colored escalation list
- **Ready work** — items available for assignment
- **Health** — system heartbeat and agent counts
- **Issues** — backlog with priority, age, labels, assignment
- **Command palette** (Cmd+K) — execute gc commands from the browser

Real-time updates via SSE (Server-Sent Events) from the API server.
