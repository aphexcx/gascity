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

- **One controller replica only.** Every city runs exactly one controller. The
  city's controller lock refuses a second controller on the same city
  directory, but nothing detects one that runs against the same city from
  another host or pod, so this is an operator rule. A hardened city has more
  at stake: the grant replay guard and the rig-create in-flight index are
  process-local, so a second controller against the same city reopens the
  grant replay window and races double-clones. On Kubernetes, run the
  controller as a single pod: under a Deployment, set `replicas: 1` and
  `strategy: { type: Recreate }`, because the default `RollingUpdate` starts
  the new pod before the old one stops.
  `contrib/session-scripts/gc-controller-k8s` runs one fixed-name pod and
  deletes the old pod before it creates the new one.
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
write_auth_verify_key = "peer:<base64 ed25519 pubkey>"   # an operator's key; a city that only mails you goes in trusted_keys_dir below
read_auth_verify_key = "peer:<base64 ed25519 pubkey>"
read_auth_required = true
```

The hardened listener uses the primary's routes and host/CORS/audit checks,
with independent write and read verifiers. It refuses (403) every supervisor-scope mutation
(above all `POST /v0/city` — city creation, which no grant can cover because a
not-yet-created city has no name to bind it to; the primary listener refuses it
too while a write key is set), the whole `/svc/*` workspace-service pass-through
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
reads on the hardened port are refused. A registered city's key does one thing
on this port: it delivers mail (`POST /v0/city/{city}/mail`). No GET or HEAD is
answered for it, and every other write it signs is refused with 403 before any
handler runs. A public TLS front, such as a Funnel or a provider's
public TLS port, can expose that port without putting peer cities on a private
network. Keep the primary listener private. Without either setting, the listener inherits
the primary's read posture and emits the G23 unauthenticated-read-plane warning,
including on loopback binds used behind a TLS front. It still needs an authenticated
network front; the primary read gate alone does not cover aggregate events or dashboard reads.

### Register or revoke trusted cities without restarting

Use a directory to let each registered city deliver mail to this city. A
directory key verifies a write grant for one operation,
`POST /v0/city/{city}/mail`. Every other mutation it signs is refused, and it
never signs a read: reads on this port need the listener's own
`read_auth_verify_key`, and without one every city read is refused:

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

The inline `write_auth_verify_key` list is merged with the directory. An
inline write key is an operator's key: a grant it signs may make every per-city
mutation. A directory key may only deliver mail. A peer that only sends mail
belongs in the directory, never in the inline list. The inline
`read_auth_verify_key` list alone verifies reads. A directory kid that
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

The supervisor's log holds one line for each write the hardened listener
decides with a grant, naming the key that signed it. `key` is `inline`,
`directory`, or `none` for a grant that did not verify: that line has `kid=""`
and the reason it failed (`bad-signature`, `expired`, `replay`, and so on). A
delivery and a refused write by city `a`'s key look like this
(`TestHardenedWriteRecord` pins the form):

```text
gc supervisor: hardened write: decision=admitted kid="a" key=directory op="POST /v0/city/{cityName}/mail" city="b" status=201 reason=ok req_id=3f9c2a1b7d004e65
gc supervisor: hardened write: decision=refused kid="a" key=directory op="POST /v0/city/{cityName}/sling" city="b" status=403 reason=scope req_id=8b1d0c4f2e6a9375
```

`req_id` matches the request log's line for the same request, which has the
path. A record line never holds the grant, a key, the request path, query or
body, a header, an error's text, or any field of a mail.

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
`--from human`. Each city holds its own private key and registers the *peer's*
public key in its trusted directory, as `<peer city name>.pub`. On city B,
`/srv/gc/trusted-cities/a.pub` holds city A's public key:

```toml
[supervisor.hardened]
port = 8447
trusted_keys_dir = "/srv/gc/trusted-cities" # a.pub: city A's public key
read_auth_required = true                   # with no read_auth_verify_key, city reads are refused
```

City A uses the same shape with city B's public key in `b.pub`. Each city can
then deliver mail to the other and nothing else. Each context's write minter
uses its own private key, signs with its own city's name as the kid, and pins
the receiving city's name.

```bash
# on city A (context "b" points at city B's hardened port; grant signed with A's key, kid "a")
gc --context b mail send mayor -s "hello from A" -m "…"
# -> stored in B with From "a/<A's identity>" (e.g. a/mayor); B's `gc mail inbox mayor` shows it.
# on city B, answering
gc --context a mail send mayor -s "Re: hello from A" -m "…"
```

The sender defaults to `<local city>/<identity>`. Use `--from` to override it.
A recipient may trust exactly one thing about the sender of a mail delivered
through a directory key: the text before the first slash is the id of the key
that delivered it, verified by this listener; everything after it is the
sending side's own word. The listener stores such a sender as
`<key id>/<name>`: unchanged when the key file is named as the sending city
names itself, prefixed with the key id otherwise. The mail is never bound to a
session of this city, and its record carries `mail.delivered_key_id`. The
promise that a key can only send as itself is the built-in mail provider's; on
the `exec:` bridge to mcp_agent_mail
(`contrib/mail-scripts/gc-mail-mcp-agent-mail`), which keeps each sender's name
and token at the sender read as a file path, it rests on one check and on the
naming rule below: the listener answers 400 to a delivered sender whose name
after the key id has a `.` or `..` segment, an empty segment, a backslash or a
control character, and no rig of this city is named as a key id.
Broadcasts with `--all` are local only. On B, a bare `gc mail reply <id>`
answers A through B's context whose `city` is `a`. With two such contexts it
exits 1 and names the `gc --context <city> mail send` form. With none it does
the same, except for a mail that the built-in mail provider stored through a
directory key: its From begins with the delivering key's id, and the bare reply
goes through the context that has that id as its `name`, dropping one leading
`<that context's city>/` from the recipient. With key file `hub.pub` and a
context `name = "hub"`, `city = "city"`, a mail from `hub/city/desk` is
answered in `city`, to `desk`. Name a context after a key file only when both
belong to the same city. For a mail sent with an inline key the From is as the
sender wrote it, and it alone picks the city.

To request a recipient turn through the direct API, run
`gc mail send --context b worker "Update" --notify --json`.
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

A send without `--notify` makes exactly one request:
`POST /v0/city/{peer}/mail`. It performs no city lookup, version request, session
resolution, or follow-up read, so the existing `grant_command` works against a
peer that refuses reads. The context currently supplies write grants only. A plain remote
`mail inbox` fails explicitly with `missing X-GC-City-Read grant` on a read-gated
peer; it never reports an empty inbox. Read the local inbox on the receiving
city, or use a freshly signed read request as above with the mail path and query
bound into its digest. Remote workflows that read or follow events likewise
need read grants; the write-only one-liner in §5 requires the private-network
configuration without the hardened read key.

**Naming rule.** A mail delivered through a directory key is never bound to a
local session. If this city has a rig named as a directory key's id, a
delivered sender can still *look* like one of that rig's agents
(`<key id>/<agent>`), and a bare reply then refuses to choose or answers the
local agent. Do not name a rig after a city that mails you. A mail sent with an
inline key is stored as the sender wrote it, and a name that is a local
session's is bound to that session.

#### Request a turn through the mail relay

The receiving relay agent files plain mail quietly. For a sealed turn request,
it files the mail first, then runs
`gc mail notify --json --require-listed --peer=<id> -- <message-id>`.
The peer ID comes from the pinned signing key, `<id>.pub`. Use the same name
in the peers folder and `trusted_keys_dir` so both routes identify the same
city. A missing or empty `mail_wake_from` list declines the relay request.
The usual wake budget and session rules still apply. The sender's receipt
confirms submission to the relay. Only the receiving city knows the outcome.

On a busy host that command can be slow. One try may take 120 seconds, or the
`tell-limit` in the relay agent's TOML. The agent files later mail meanwhile.

| The agent's log says | Meaning |
|---|---|
| `told ... via=wake-policy` | The turn was requested. |
| `told ... via=read` | The mail has been read, so no further try is made. |
| `declined` | The recipient's wake rules gave no turn. |
| `tell-failed ... next=5m0s` | One try failed. The next follows after that pause. |
| `tell-dropped ... reason=removed` | The mail was archived or deleted after a failed try. No further try is made. |
| `tell-gave-up` | No further try is made. The mail is filed, and no try to tell its recipient is known to have worked. |

Waiting tries survive a restart of the agent.

Older receiving agents discard mail carrying a turn request. Upgrade in this
order, including both directions of a two-way connection.

1. Set each recipient's wake list first. At a hub receiving from two boxes,
   add `mail_wake_from = ["city:box-a", "city:box-b"]` to the recipient's
   agent configuration. On each box, add `mail_wake_from = ["city:citadel"]`
   if the hub's relay ID is `citadel`. Keep existing entries and add each
   authorized sender once. Leave `mail_wake_start` unchanged unless the
   recipient should also start when stopped.
2. Upgrade `gc` and `gc-mail-relay` at every receiver. Keep each sending
   door at its default `door-notify = "off"` in the relay agent's TOML.
   The door rejects the `notify` field with HTTP 422 so `gc mail send`
   retries once as plain mail. Check inboxes during this quiet interval.
3. Once every destination of a door can read flagged mail, set
   `door-notify = "on"` and restart that agent. Only sends with `--notify`
   request a turn. The standalone `gc-mail-relay send` bypasses the door.
   Use its `--notify` flag only with upgraded receivers.

Before rolling a receiver back, disable turn requests on every door sending
to it and restart those agents. Stop standalone flagged sends too. Let the
upgraded receiver finish filing queued and set-aside mail, and its waiting
tries, before downgrading. An older agent does not make them.
Remove the `door-notify` and `tell-limit` settings from the downgraded agent's
configuration. Older agents reject unknown settings.

#### See which mail layouts a peer reads

An agent cannot read a mail in a layout it does not know, and the sender never
hears of it. So each city's relay agent publishes a **layout record**: the names
of the mail layouts it reads and the largest envelope it takes, signed with the
city's signing key. The relay hands the record to the city's peers under the
same pair rule as the key statement. A sender may use a newer layout only for a
peer whose live record names it. Today the only name is `mail-v1`, the layout
every agent reads, so no mail changes yet.

A record lives for one hour, and the agent renews it every 15 minutes. A sender
takes any doubt as a no: no record, one that has run out, a signature that is
not the pinned key's, one older than the last seen, or no answer from the relay.

| The agent's log says | Meaning |
|---|---|
| `layouts-published` | The relay holds this city's record. Renewals are not logged. |
| `layouts-unpublished reason=no-route` | The relay is older than layout records. The agent tries again every 15 minutes, and mail runs as before. |
| `layouts-unpublished` with another reason or status | The relay did not take the record. The agent tries again, and mail runs as before. |

The health answer on the agent's `socket` lists every pinned peer under
`peer_layouts`, as of the agent's last look, at most 15 minutes ago:

```bash
curl --silent --unix-socket /path/to/agent.sock http://agent/healthz | jq .peer_layouts
```

Upgrade the relay first, then the agents in any order. An agent upgraded before
its relay publishes its record within 15 minutes of the relay's upgrade.

- **Rolling an agent back** needs no step for the record. Every agent publishes
  its key statement when it starts, and that ends the city's record at once.
- **Rolling the relay back** leaves every peer without a record, so senders keep
  to the layout every agent reads. The older relay opens the same store.

One gap stays: a mail already sent in a newer layout when its receiver is rolled
back. The older agent cannot read it. Before rolling a receiver back, stop
sending it mail in the newer layout and let the upgraded agent finish filing
what is queued.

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
  double-clones. Run exactly one controller per city (on Kubernetes,
  `replicas: 1` with the `Recreate` strategy).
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
