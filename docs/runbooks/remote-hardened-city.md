---
title: Operate a Direct Hardened City from the gc CLI
description: Stand up a self-hosted city that accepts remote writes over a signed X-GC-City-Write grant, wire a gc context to it, and run rig add --git-url and sling against it — with the threat posture and accepted residual risks stated up front.
---

This runbook is for operators standing up a **direct, self-hosted, hardened
city** that a `gc` client mutates over the HTTP+SSE control plane — no hosted
edge, no external broker. The capstone it enables is the one-liner:

```bash
gc --context prod rig add --git-url https://github.com/org/repo.git --name web \
  && gc --context prod sling <agent> <bead-id>
```

`rig add --git-url` drives **server-side** provisioning (the server clones the
repo, inits beads, composes packs) and `sling` routes an existing bead into the
new rig — both authenticated by a fresh, request-bound grant your machine mints.

> **Read [Prerequisites and threat posture](#1-prerequisites-and-threat-posture)
> first.** A write key alone leaves reads exposed. For a public TLS front, use
> the separate supervisor hardened listener with both read and write keys.

## 1. Prerequisites and threat posture

- **One controller replica only.** The grant replay guard and the rig-create
  in-flight index are process-local. A second controller against the same city
  reopens the grant replay window and races double-clones. Nothing in code
  detects a second replica — this is an operator rule.
- **Protect reads as well as writes.** With only write-auth, anyone who can
  reach the port can read beads, mail, session transcripts, and events, including
  rig-provisioning progress. Keep that configuration behind an authenticated
  proxy, private network, or firewall. With `read_auth_verify_key` set on
  `[supervisor.hardened]`, city reads require grants signed by that key. With
  `trusted_keys_dir` and no `read_auth_verify_key`, every city read is refused:
  directory keys sign writes only. Either way, only `/health` and `/v0/cities`
  remain public; other reads outside the city API are refused. That port alone
  may sit behind a public TLS front. The primary listener and standalone `[api]`
  read posture are unchanged.
- **TLS.** `gc` refuses a plain-`http` non-loopback URL at context validation.
  Terminate TLS in front of the city and, if the cert is private, pass its CA to
  the context with `--ca-file`.

## 2. Mint the city keypair

The server holds only the **public** key; the private key stays on the operator
machine (`0600`). `gc-write-mint` accepts a PEM PKCS#8, or a raw / hex / base64
32-byte ed25519 seed.

```bash
mkdir -p ~/.gc/keys && chmod 700 ~/.gc/keys

# Generate a PKCS#8 private key.
openssl genpkey -algorithm ed25519 -out ~/.gc/keys/city.ed25519
chmod 600 ~/.gc/keys/city.ed25519

# Extract the raw 32-byte public key and base64 it for the server config.
openssl pkey -in ~/.gc/keys/city.ed25519 -pubout -outform DER \
  | tail -c 32 | base64
# -> <base64 ed25519 pubkey>
```

The verify key is configured as `kid:base64pub` (comma-separable for rotation),
e.g. `k1:<base64 ed25519 pubkey>`.

## 3. Configure and boot the hardened city

`city.toml`:

```toml
[api]
port = 9443            # behind the TLS front
bind = "0.0.0.0"       # non-loopback => read-only unless allow_mutations
allow_mutations = true
write_auth_verify_key = "k1:<base64 ed25519 pubkey>"
```

**Exactly one key source.** The `GC_CITY_WRITE_PUBKEY` env **overrides** the
config key — set one, never both. `GC_CITY_WRITE_EPOCH_FLOOR` is env-only.

**Boot behavior matrix:**

| Bind + config | Result |
|---|---|
| verify key present | boots hardened; prints the loud read-plane warning (below) |
| no key, no ack | **refuses to boot** (G10 fail-closed) |
| no key + `write_auth_allow_unverified = true` (or `GC_CITY_WRITE_ALLOW_UNVERIFIED=1`) | boots with an **unauthenticated write plane** — only ever behind a trusted network front |

On any non-loopback bind that allows mutations, boot now emits a **loud
warning** naming the unauthenticated read surface — this is expected:

```text
WARNING: 0.0.0.0 is a non-loopback bind with mutations enabled — the READ plane is UNAUTHENTICATED.
  Anyone who can reach this port can read, with no credential:
    - beads (work items and their payloads) and mail
    - session peeks and full transcripts
    - the event stream, including 202 rig-provisioning progress
  Write-auth gates MUTATIONS only (posture: grant-gated — every mutation requires a signed X-GC-City-Write grant).
  A network/TLS front (reverse proxy, private network, or firewall) is REQUIRED, not optional.
```

With the ack knob instead of a key, the posture line reads `UNVERIFIED — no
write-auth verify key is set; mutations are gated ONLY by the network front`.

**Supervisor-managed variant.** A `gc supervisor` deployment must list the
public hostname in `[supervisor] allowed_hosts` or every request dies **421**.
The standalone `gc controller` allows any host (the network front is the
boundary), so it needs no `allowed_hosts`.

**Supervisor that is ALSO a local control plane: `[supervisor.hardened]`.**
`[supervisor] write_auth_verify_key` gates *every* per-city mutation on the
supervisor's single listener — including the ones first-party callers make with
only the CSRF header (the dashboard SPA, workspace-service adapters such as a
chat bridge posting `POST /v0/city/{c}/session/{id}/messages`, the local gc
client). On a machine where the supervisor is the trusted loopback control
plane *and* must accept remote writes, put the grant gate on a **second
listener** instead and leave the primary loopback listener as it is:

```toml
[supervisor]
port = 8372                       # primary, loopback, first-party (unchanged)
allowed_hosts = ["city.example.ts.net"]

[supervisor.hardened]
bind = "127.0.0.1"                # default; reachable only through the TLS front on this host
port = 8447
write_auth_verify_key = "peer:<base64 ed25519 pubkey>"   # or use trusted_keys_dir below
read_auth_verify_key = "peer:<base64 ed25519 pubkey>"
read_auth_required = true
```

The hardened listener uses the primary's routes and host/CORS/audit checks,
with independent write and read verifiers. It refuses (403) every supervisor-scope mutation
(above all `POST /v0/city` — city creation with a caller-chosen
`start_command`, which write-auth exempts because a not-yet-created city has
no name to bind a grant to), the whole `/svc/*` workspace-service pass-through
(any method — a GET can be a WebSocket upgrade the proxy then tunnels), and any
protocol upgrade on any path. With a read key or trusted-key directory set,
`/v0/city/{city}/…` mutations require write grants, and reads require a grant
signed by the hardened read key; with a directory and no read key, those reads
are refused. `/health` and `/v0/cities`
stay public, including the city names, paths, and status in the city list.
Aggregate events, the dashboard and its `/api/*` routes, and static files are
refused on that port.
Front the hardened port with your TLS edge and register that URL as the peer's
context. Boot is fail-closed
and all-or-nothing: an enabled hardened port without a key, a hardened port
equal to the primary address, a hardened kid that also appears in the primary
key list for the same audience (each verifier keeps its own single-use replay
guard), `read_auth_required = true` without a hardened read key or `trusted_keys_dir`, a read-only
primary bind, or a hardened bind failure refuses to start with **no** listener
up. `GC_CITY_WRITE_PUBKEY`, `GC_CITY_READ_PUBKEY`, and `GC_CITY_READ_REQUIRED`
belong to the primary gates; they cannot supply or replace the hardened keys.
The hardened read verifier shares the `GC_CITY_READ_EPOCH_FLOOR` revocation
floor and uses the audience `gc-city-read`.

With `read_auth_verify_key` set, city reads on the hardened port need a grant
signed by that key. With `trusted_keys_dir` and no `read_auth_verify_key`, city
reads on the hardened port are refused; registered cities send with write grants
and read nothing there. A public TLS front, such as a Funnel or a provider's
public TLS port, can expose that port without putting peer cities on a private
network. Keep the primary listener private. Without either setting, the listener inherits
the primary's read posture and emits the G23 unauthenticated-read-plane warning,
including on loopback binds used behind a TLS front. It still needs an authenticated
network front; the primary read gate alone does not cover aggregate events or dashboard reads.

### Register or revoke trusted cities without restarting

Use a directory to trust each city's public key for write grants, so a
registered city can send mail and other mutations. A directory key never signs
a read: reads on this port need the listener's own `read_auth_verify_key`, and
without one every city read is refused:

```toml
[supervisor.hardened]
port = 8447
trusted_keys_dir = "/srv/gc/trusted-cities"
trusted_keys_reload_interval = "60s" # default; "0" disables the timer
read_auth_required = true            # starts; with no read_auth_verify_key, city reads are refused
```

Each regular file is named `<kid>.pub` and contains standard base64 of the
32-byte Ed25519 public key on one line. A trailing newline and comment lines
starting with `#` are allowed. Keep the directory and files writable only by
the supervisor's user (for example, modes `0700` and `0600`). World-writable
directories/files and symlink files are refused. Files without `.pub` are
ignored, so a writer can stage a file and atomically rename it to `<kid>.pub`.

To trust a new city, write its `<kid>.pub` into `trusted_keys_dir`, then run
`gc supervisor reload` or wait one interval. To revoke it, remove the file and
reload or wait. Removing the last key keeps both grant gates active and rejects
all directory-signed writes. A reload never changes the read keys. The single-use
grant record survives every reload.

The inline `write_auth_verify_key` list is merged with the directory; the
inline `read_auth_verify_key` list alone verifies reads. A directory kid that
also appears in either inline list, or in the primary listener's write or read
key list, is an error. Inline hardened read and write keys may share kids, but a
kid cannot also appear in the primary listener's key list for the same audience.
Inline lists and directory settings are read at startup; only directory contents
reload.

| Condition | Result |
|---|---|
| Missing, unreadable, or world-writable directory at boot | Startup refuses before either listener binds |
| Malformed or unsafe individual file at boot | File is named and refused; valid files still load; the write plane needs a usable key |
| Inline/directory duplicate kid or primary/hardened collision | Startup refuses; a later reload keeps the previous set |
| Failed directory read or malformed/unsafe file during reload | One diagnostic line names the failure; the previous write key set remains active |
| Valid reload, including removal of all keys | The write verifier changes and the read gate stays as it was; in-flight requests finish with their existing snapshot |

Explicit reload refreshes keys **after** city reconciliation and before the
control-socket acknowledgement. This keeps the existing reconciliation order;
the independent timer refreshes trust without waiting for a reconcile request.
Read grants use `gc-write-mint --aud gc-city-read` with the GET/HEAD request
binding described below. Context-driven read-grant minting is still a separate
client feature; `gc --context` currently supplies write grants only.

## 4. Configure the client context

```bash
gc context add prod \
  --url  https://city.example.com:9443 \
  --city example-city \
  --grant-command "gc-write-mint --kid k1 --key ~/.gc/keys/city.ed25519 --city example-city" \
  --ca-file ~/.gc/keys/city-front-ca.pem   # only if the TLS front uses a private CA

gc context current    # dry-run: prints the winning tier and what it shadowed
```

The context is stored `0600` in `$GC_HOME/contexts.toml`. **Pin `--city` on the
minter** — `gc-write-mint` refuses to sign a request for any other city. The
grant command re-validates the audience and city and recomputes the request
digest before signing; the private key never enters `gc`.

For a read, mint with `--aud gc-city-read` and attach `X-GC-City-Read`.
This example binds one grant to a query-free bead listing. Each request,
including a retry or stream reconnect, needs a fresh grant:

```bash
export GC_GRANT_INFO="$(python3 -c '
import hashlib, json
path = "/v0/city/example-city/beads"
body_hash = hashlib.sha256(b"").hexdigest()
digest = hashlib.sha256(("GET\n" + path + "\n" + body_hash).encode()).hexdigest()
print(json.dumps(dict(version="gascity.dev/city-write-grant/v1",
    aud="gc-city-read", city="example-city", method="GET", path=path,
    canonical_query="", body_sha256=body_hash, req_digest=digest)))
')"
read_grant="$(gc-write-mint --aud gc-city-read --kid peer \
  --key ~/.gc/keys/city.ed25519 --city example-city)"
curl --fail-with-body -H "X-GC-City-Read: $read_grant" \
  https://city.example.com:8443/v0/city/example-city/beads
unset GC_GRANT_INFO read_grant
```

The version string remains `gascity.dev/city-write-grant/v1`: read and write
grants share the request-binding format, with distinct audiences.

## 5. The one-liner

```bash
gc --context prod rig add --git-url https://github.com/org/repo.git --name web \
  && gc --context prod sling <agent> <bead-id>
```

Expected transcript:

```text
# stderr — the resolved target echo
target: example-city @ https://city.example.com:9443 (context: prod, cred: grant:gc-write-mint …, source: flag --context)

# stdout — streamed provisioning progress, then the terminal line
Cloning rig working tree from git
Adding rig 'web'...
Prefix: web
Default branch: main
Initialized beads database
Generated routes.jsonl for cross-rig routing
Rig added.
provisioned → web (prefix web, branch main)

# stdout — the sling result
slung → <agent> (<bead-id>)
```

Watch the provision live from a second terminal:

```bash
gc --context prod events --follow --type rig.provision.progress \
  --payload-match request_id=<id>
```

**Remote sling contract.** A remote sling is the **2-arg explicit-target,
existing-bead** shape only: `gc --context prod sling <agent> <bead-id>`. Inline
text, `--stdin`, and the 1-arg target-inference form are refused (a remote city
cannot see your local rig config or create a local bead).

### 5a. Cross-city mail (city ↔ city, real sender identity)

Two hardened cities can mail each other with `gc` alone — no ssh, no
`--from human`. Each city holds its own private key and configures the *peer's*
public key (kid = peer city name) as both hardened verify keys. On city B:

```toml
[supervisor.hardened]
port = 8447
write_auth_verify_key = "a:<city A public key>"
read_auth_verify_key = "a:<city A public key>"
read_auth_required = true
```

City A uses the same shape with city B's public key and kid `b`. Each context's
write minter uses its own private key and pins the receiving city's name.

```bash
# on city A (context "b" points at city B's hardened port; grant signed with A's key, kid "a")
gc --context b mail send mayor -s "hello from A" -m "…"
# -> stored in B with From "a/<A's identity>" (e.g. a/mayor); B's `gc mail inbox mayor` shows it.
# on city B, answering
gc --context a mail send mayor -s "Re: hello from A" -m "…"
```

The sender defaults to `<local city>/<identity>`. Use `--from` to override it.
Broadcasts with `--all` are local only. On B, a bare `gc mail reply <id>`
answers A through B's context whose `city` is `a`. With no such context, or
with two, it exits 1 and names the `gc --context <city> mail send` form. The
From alone picks the city, so the answer goes to the city the From names,
which may not be the city the mail came from.

To request a recipient turn, run `gc mail send --context b worker "Update" --notify --json`.
The receiving city stores the mail, then decides the request by the recipient's
`mail_wake_from` list. A local send differs: there an explicit `--notify` wins
over the list.

| Recipient in the receiving city | The remote request |
|---|---|
| has no `mail_wake_from` list | is handled as an explicit request, for any registered key |
| lists `city:<kid>`, where `<kid>` is the key that signed the request | is accepted when the recipient's state allows a reminder, up to three wakes per recipient and peer city in 15 minutes |
| has a list without that entry | is declined |

The receiving city takes the sender from the key its write gate verified, never
from the From the mail writes. `human` and a local agent's name on a list are
therefore matched only by a command run inside that city, and a request with no
signed grant is declined for a recipient that has a list. To let city A's mail
wake `worker` on B, name A's key id on B:

```toml
[[agent]]
name = "worker"
mail_wake_from = ["human", "city:a"]
mail_wake_start = true # without it, listed mail reminds a running worker and never starts a stopped one
```

The `<kid>` follows the rule for a key file's name in `trusted_keys_dir`: not
empty, no surrounding spaces, no colon and no comma. Once a peer's key is
revoked its mail is refused at the gate, so no list needs editing: a key file
removed from `trusted_keys_dir` stops verifying at the next reload, an inline
key at the next supervisor restart. Take the `city:` entries
out before rolling gc back to a build that predates them, because an older build
refuses a configuration that holds one.

The response reports `notified: true` when the peer accepts the request and
`notified: false` when it declines. A declined request leaves the mail in the
inbox. If an older peer rejects the `notify` field, the sender retries once
without it and reports `notified: false`.

Mail that arrives through the mail relay meets the same list. The relay agent
files each mail it opened under a peer's pinned key, then runs
`gc mail notify --peer <id> <message-id>`, where `<id>` is that peer's city id
on the relay: the name of its `<id>.pub` file in the agent's peers folder. A
recipient with a list is woken only when the list names `city:<id>`, within
the same budget; one with no list gets the explicit request. A declined wake
leaves the mail in the inbox. Give a peer's key file the same name in
`trusted_keys_dir` and in the relay agent's peers folder, so one `city:` entry
names one city whichever way its mail comes.

A send without `--notify` makes exactly one request:
`POST /v0/city/{peer}/mail`. It performs no city lookup, version request, session
resolution, or follow-up read, so the existing `grant_command` works with both
keys enabled. The context currently supplies write grants only. A plain remote
`mail inbox` fails explicitly with `missing X-GC-City-Read grant` on a read-gated
peer; it never reports an empty inbox. Read the local inbox on the receiving
city, or use a freshly signed read request as above with the mail path and query
bound into its digest. Remote workflows that read or follow events likewise
need read grants; the write-only one-liner in §5 requires the private-network
configuration without the hardened read key.

**Naming rule.** The peer stores an unknown sender literally, but if it has a
*session* whose alias equals the qualified sender (a rig named after the sending
city, so `citadel/mayor` is one of its own agents) its beadmail binds the
message to that local session and a reply routes there. Do not name a rig after
a city that mails you.

## 6. Failure and resume recipes

The CLI prints these recipes itself; here is what each means.

- **Lost stream / deadline** (`rig_stream_lost`, `rig_stream_deadline`): the
  provision **continues server-side**. Resume idempotently by re-running the
  *exact* printed command — same `--request-id`, same digest-affecting flags
  (`--name` / `--prefix` / `--default-branch` / `--git-url`). An omitted flag
  must stay omitted, or the digest mismatches and the server returns 409. Or
  watch passively:

  ```bash
  gc --context prod events --watch --type request.result.rig.create \
    --payload-match request_id=<id>
  ```

- **`rig_provision_failed`** (e.g. `clone_failed`, `blocked_host`): the server
  **rolled back to no-rig**. Retry the **same `--request-id`** to re-clone
  cleanly — the rolled-back record is re-executable.

- **`rig_name_conflict` with an in-flight id**: another request is already
  provisioning that name. Watch *its* stream (the printed recipe); never re-POST
  your body under its id (that 409s).

- **SPA 401 by design.** The dashboard loads fine but **401s on every
  mutation** — it mints no grant. Operate writes through `gc` with the grant.

- **401 on `gc` mutations.** The context lacks a `grant_command`, the kid/key
  mismatches the server, or the epoch floor moved. Check the server audit log;
  the client-facing body is deliberately generic (no verification oracle).

## 7. Validate (the manual real-clone proof)

The automated tests stub the git-fetch boundary, so this is the honest home for
the real-git / real-DNS / real-TLS proof. Run it once per release against a
hardened city fronted by TLS, with a **real** public repo URL:

1. **Boot warning present.** Restart the city; confirm the unauthenticated
   read-plane warning from [§3](#3-configure-and-boot-the-hardened-city) prints.
2. **Grant-less mutation 401s.** A raw `curl` POST with only the CSRF header is
   refused:

   ```bash
   curl -sS -o /dev/null -w '%{http_code}\n' -X POST \
     -H 'X-GC-Request: true' \
     https://city.example.com:9443/v0/city/example-city/rigs
   # -> 401
   ```
3. **`/svc` mutation 403s.** A workspace-service mutation is refused on a
   hardened bind (G11):

   ```bash
   curl -sS -o /dev/null -w '%{http_code}\n' -X POST \
     -H 'X-GC-Request: true' \
     https://city.example.com:9443/v0/city/example-city/svc/whatever
   # -> 403
   ```
4. **The one-liner succeeds** against a real repo (the transcript in
   [§5](#5-the-one-liner)).
5. **Replay is idempotent.** Re-run the rig-add with the same `--request-id`:

   ```text
   exists → web (idempotent replay)
   ```

## 8. Accepted residual risks

These are known and accepted for the direct-hardened deployment. Treat them as
operating constraints, not bugs.

- **Single-replica only.** The replay guard (grant `jti`) and the rig-create
  in-flight index are process-local. A second controller against the same city
  reopens grant replay (bounded by the ≤2 m TTL + 30 s skew) and races
  double-clones. Run exactly one controller per hardened city.
- **Read plane without a hardened read key or trusted-key directory.** Anyone
  who reaches a write-only port can read its exposed data. An authenticated network front remains
  mandatory for that configuration. Both hardened keys protect the separate
  port; they do not protect the primary listener.
- **Same-user grant trust.** Anyone who can exec as the operator user can run
  `grant_command` and mint valid grants. `0600` on `contexts.toml` and the key
  file is the boundary; treat helper-exec access as write access. (A credential
  embedded in a `--git-url` is also argv-visible to a same-user `ps` during the
  server-side clone — an accepted residual.)
- **Repo-content trust (single-tenant).** The clone hardening blocks transport
  abuse (`ext::` / `file://` / SSRF / hooks / submodules), but the **cloned
  content** then runs inside pipeline agents. Only add repos you would run
  locally.
- **DNS-rebinding TOCTOU.** The strict SSRF fence resolves once, fail-closed;
  git re-resolves at fetch. Redirects are refused and rebind-to-SERVFAIL is
  blocked, but a fast A-record flip between fence and fetch remains
  theoretically open — the host's egress firewall is the backstop.
