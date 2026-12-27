# Hook Event Vocabulary

Gas City wires per-provider hook configs into a small set of coordination
commands (`gc prime --hook`, `gc handoff --auto`, and prompt-submit
`gc hook run --timeout 15s --timeout-exit-code 0 -- ...` wrappers around
`gc nudge drain --inject` / `gc mail check --inject`). Each provider names its hook events differently;
this document maps Gas City's canonical events to the provider's native
name for each, plus where the wiring lives on disk.

The mapping exists primarily so future contributors can audit coverage
gaps at a glance — see [`gastownhall/gascity#672`](https://github.com/gastownhall/gascity/issues/672)
("non-Claude provider parity") for the audit that motivated it.

## File layout

Provider hook configs live in two places:

- `internal/hooks/config/claude.json` — Claude-specific settings (this directory).
- `internal/bootstrap/packs/core/overlay/per-provider/<provider>/…` — every other
  provider, scoped under that provider's expected dotfile path
  (e.g. `codex/.codex/hooks.json`, `cursor/.cursor/hooks.json`).

Installation walks the pack overlay during `gc start` / `gc rig boot`,
materializing the per-provider files into each agent's working directory.

## Event mapping

✓ = wired today. — = not wired (either the provider does not expose
the event, or it does but Gas City has not opted in yet).

| Canonical event | claude | codex | cursor | copilot | gemini | antigravity | opencode | omp | pi | kimi |
|---|---|---|---|---|---|---|---|---|---|---|
| session start    | `SessionStart` ✓ | `SessionStart` ✓ | `sessionStart` ✓ | `sessionStart` ✓ | `SessionStart` ✓ | `PreInvocation` ✓ | `session.created` ✓ | `session_start` ✓ | `session_start` ✓ | `SessionStart` ✓ |
| pre-compaction   | `PreCompact` ✓   | `PreCompact` ✓   | `preCompact` ✓   | `preCompact` ✓   | `PreCompress` ✓  | — | `session.compacted` ✓ | `session_compact` ✓ | `session_compact` ✓ | — |
| user prompt submit | `UserPromptSubmit` ✓ | `UserPromptSubmit` ✓ | `beforeSubmitPrompt` ✓ | `userPromptSubmitted` ✓ | — | — | — | — | — | — |
| before agent run | —                | —                | —                | —                | `BeforeAgent` ✓  | `PreInvocation` ✓ | —                | `before_agent_start` ✓ | `before_agent_start` ✓ | — |
| between tool calls | `PostToolUse`, `PostToolUseFailure`, `Stop` ✓ | — | — | — | — | — | — | — | — | — |

### Gas City command bindings

For each provider where a row above is ✓, the wired command is one of:

- **session start** → `gc prime --hook` (loads context, drains hooks).
- **pre-compaction** → `gc handoff --auto "context cycle"` (capture state
  before the provider compacts the conversation).
- **user prompt submit** / **before agent run** → bounded `gc hook run`
  wrappers around `gc nudge drain --inject` and/or `gc mail check --inject`
  (inject pending agent-to-agent messages into the upcoming prompt without
  letting a wedged data-plane command block the provider hook). A wrapper that
  drops unfinished output at the time limit says so in one line, in the format
  the command was asked for. Cursor gets none, because `beforeSubmitPrompt` has
  no field that reaches the model, and neither does a `Stop` event.

- **between tool calls** → `gc nudge drain --tool-hook` (gives the model the
  messages that arrived during its turn). See below.

Some providers fold both injection commands into a single hook entry;
others split them. The exact wiring lives in the per-provider config —
this README only documents the event vocabulary, not the command shape.

Antigravity currently exposes `PreInvocation` for before-model-call
injection. Gas City wires prime, nudge-drain, and mail-check through
separate named `PreInvocation` hooks in `.agents/hooks.json`; no
pre-compaction hook is installed because Antigravity does not expose one.

## Messages between tool calls

A session started with `GC_TOOL_CONTEXT=1` in its environment gets every message
at its next tool call instead of after its turn: a channel or direct line sent
through the session API, and the reminder of a mail sent with `--notify`. Set it
in the `env` of an agent, a provider, an upstream or the workspace; gc looks for
it in the configuration, and what a session has from elsewhere does not count,
nor does a value that is written as a variable. It needs a Claude Code session,
whatever name the provider has, because only the Claude settings wire the hooks
(`claude-tool-hooks.json`), and it takes effect when the session is next started.

While the configuration sets it nowhere, gc does nothing for it: the settings file
holds none of the three hooks, and the next install takes out those of an earlier
one; the controller does not look for waiting messages, once those that were left
before are in the nudge queue; and no message asks a session for the setting. The
settings file is one for the whole city, so as soon as one agent has the setting
every Claude session that starts from then on runs a short shell after each tool
call and each turn. Without the setting that shell does not start gc.

The three hooks are gc's own only as gc writes them. One whose matcher, timeout or
any other field somebody changed is theirs: an install leaves it as it is, and puts
gc's own beside it while the configuration has the setting.

- gc leaves the message as a file in `.gc/tool-context/`. The next `PostToolUse`,
  `PostToolUseFailure` or `Stop` hook gives it to the model. A hook in a subagent
  leaves it to the main turn.
- One hook gives as many messages as Claude Code shows whole (10,000 characters).
  The rest wait for the next hook, in order.
- An idle session, a client that is not Claude Code and a message too long for one
  hook get the delivery that they get without the setting.
- No hook runs after an interrupt or an API error. The controller looks every
  five seconds for a message that has waited ten seconds beside an idle, stopped or
  ended session, and gives it to the nudge queue. It starts no session for it.
- A message for a session that runs a single long tool call waits for that
  call's end.
- The hooks have entries of their own, so a city's hook for the same event stands
  beside them, whatever its matcher is.

## Adding a new provider hook

1. Find the provider's native event name in its documentation. Do not
   guess — wiring a non-existent event silently no-ops and looks fine in
   review.
2. Add an entry to the provider's hook config file under the right path
   (see "File layout" above). For new providers, create the directory
   under `internal/bootstrap/packs/core/overlay/per-provider/<provider>/`.
3. Update the event table above with the new row or column.
4. If the provider supports `BuiltinProviderSpec.SupportsHooks` in
   `internal/worker/builtin/profiles.go`, flip it to `true` for that
   provider.

## Known gaps

- **kiro pre-compaction** — Kiro's hook config (under
  `.kiro/agents/gascity.json`) wires `agentSpawn` and `userPromptSubmit`
  but has no pre-compaction event. Kiro does not currently document a
  hook fired before context compaction; add a row here and wire
  `gc handoff --auto` if/when Kiro exposes one. Tracked under the parent
  audit (#672 gap 3).
