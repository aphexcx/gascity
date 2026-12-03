---
title: Web dashboard
description: Open the built-in web dashboard for all your cities with gc dashboard.
---

The Gas City supervisor hosts a built-in web dashboard. It is a single-page app
compiled into the `gc` binary, so there is nothing extra to install.

## Open it

With the supervisor running (`gc supervisor start`), run `gc dashboard` in a
terminal:

```bash
gc dashboard
# Dashboard: http://gc-7f3kq2….localhost:52731/__gc_dashboard/enter?token=…
# gc dashboard serves it from this terminal until you press Ctrl-C; the address works once.
```

`gc dashboard` serves the dashboard on a local port of its own and opens it in
your browser. It passes every request to the supervisor over the supervisor's
API socket, so it works whether or not the supervisor still listens on a TCP
port. One supervisor serves every registered city: pick the city you want from
the switcher in the dashboard header.

The printed address carries a **one-time token**. Your browser's first visit
trades it for a session, and the address stops working after that. Keep the
command running while you use the dashboard; press Ctrl-C to stop it. If it
stops serving on its own, it says why and exits with status 1. Nothing is left
listening, and the next run prints a new address.

| You run | What happens |
|---|---|
| `gc dashboard` | Serves, prints the address, and opens your browser |
| `gc dashboard --no-open` | Serves and prints the address without opening a browser |
| `gc dashboard serve` | The same command under a second name |
| `gc dashboard --api <url>` | Passes requests to that API address instead of the supervisor's socket |
| Any of these with no terminal (a script or an agent), while the supervisor can serve it | Prints one line saying to run `gc dashboard` in a terminal, and exits |
| Any of these with no supervisor running, in a terminal or not | Prints how to start it, and exits |

<Note>
While `legacy_tcp_listener` is on (the default) the supervisor also serves the
dashboard at its own TCP address, `http://127.0.0.1:8372/`, and its start lines
print that address. With `legacy_tcp_listener = false` in
`~/.gc/supervisor.toml`, the API is served only on its owner-only socket (see
[Reach the API](/reference/api#reach-the-api)) and the start lines say the
supervisor has no browser address. `gc dashboard` uses the socket either way.
</Note>

## What it shows

The dashboard reads the supervisor's typed API through that port, so it
reflects live state: agents and their sessions, beads, mail, formula runs, and a
health view (system, local tools, per-rig store health, and the dolt store
trend).

## Security posture

`gc dashboard` is for the person at the machine:

- It listens on loopback only (`127.0.0.1` and `::1`) at a port the system
  picks, under a host name made for this run (`gc-<random>.localhost`).
  Browsers resolve `.localhost` names to loopback themselves. If it cannot
  listen on `::1` as well, it does not start, unless the machine has no IPv6
  loopback at all: then it listens on `127.0.0.1` alone, and its address names
  `127.0.0.1` itself, so the browser is never sent to a `::1` it does not hold.
  The session cookie is then scoped to `127.0.0.1`, which browsers do not
  separate by port.
- The token gives your browser a session cookie for that host name alone. A
  request without the session, for another address, or from another page is
  refused before it reaches the supervisor.
- The browser is opened on a small page in a folder only your account can open,
  so the token is never on a command line. The page is removed once the token is
  used.
- Browser mutations carry the supervisor's `X-GC-Request` CSRF header.
- When the supervisor binds a non-localhost address without
  `allow_mutations`, it runs read-only and the dashboard disables its mutating
  controls.

## Turn it off

Set `GC_SUPERVISOR_DASHBOARD=0` before starting the supervisor to run a
typed-API-only supervisor with no embedded dashboard.
