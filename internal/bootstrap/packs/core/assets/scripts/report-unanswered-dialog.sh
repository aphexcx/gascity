#!/usr/bin/env bash
# report-unanswered-dialog — tell the escalation recipient about a session that
# stands at a dialog gc could not answer.
#
# gc answers some dialogs by itself before it types a message. When such a
# dialog stays up, or the screen does not show for certain that it is that
# dialog, gc sends no key, refuses the message and records
# session.dialog_unanswered. Every retry of the message repeats the event; this
# script mails once per standing, naming the session and the ticket it holds.
#
# The mail goes through escalate.sh, so its recipient is the city's own
# (GC_ESCALATION_RECIPIENT, default "human"). A mail that did not go out is not
# recorded, and the next event sends it.
#
# State: $GC_PACK_STATE_DIR/unanswered-dialog-state.json, by session name, since
# not every event carries the session's id: {"seen": epoch, "reported": epoch}.
# It is saved after every mail, so a run that is cut off repeats none. A session
# is reported anew when it was not refused for GC_UNANSWERED_DIALOG_FORGET_SECONDS
# before, and again after GC_UNANSWERED_DIALOG_REMIND_SECONDS of refusals: a
# second dialog soon after the first looks like the first from here.
#
# Runs as an exec order (no LLM, no agent, no wisp).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$SCRIPT_DIR/_bd_trace.sh" "report-unanswered-dialog"

if ! command -v jq >/dev/null 2>&1; then
    echo "report-unanswered-dialog: jq is required but not found in PATH" >&2
    exit 1
fi

CITY="${GC_CITY:-.}"
# Must exceed the controller's event-trigger cadence, so no event is missed.
LOOKBACK="${GC_UNANSWERED_DIALOG_LOOKBACK:-10m}"
# Must exceed LOOKBACK, or one event would be reported twice.
FORGET_SECONDS="${GC_UNANSWERED_DIALOG_FORGET_SECONDS:-1800}"
REMIND_SECONDS="${GC_UNANSWERED_DIALOG_REMIND_SECONDS:-14400}"
PACK_STATE_DIR="${GC_PACK_STATE_DIR:-${GC_CITY_RUNTIME_DIR:-$CITY/.gc/runtime}/packs/core}"
STATE_FILE="$PACK_STATE_DIR/unanswered-dialog-state.json"
mkdir -p "$PACK_STATE_DIR"

# The same search order as the other core scripts, so a pack can override it.
resolve_escalate_script() {
    local candidate pack
    if [ -n "${GC_ESCALATE_SCRIPT:-}" ]; then
        printf '%s\n' "$GC_ESCALATE_SCRIPT"
        return
    fi
    for pack in ${GC_ESCALATE_SEARCH_PACKS:-gastown maintenance bd core}; do
        candidate="${GC_SYSTEM_PACKS_DIR:-$CITY/.gc/system/packs}/$pack/assets/scripts/escalate.sh"
        if [ -x "$candidate" ]; then
            printf '%s\n' "$candidate"
            return
        fi
    done
    printf '%s\n' "$SCRIPT_DIR/escalate.sh"
}

# held_tickets NAME prints the in-progress tickets of the session in SESSIONS.
held_tickets() {
    local row rig
    row=$(printf '%s' "$SESSIONS" | jq -c --arg name "$1" \
        'first(.sessions[] | select(.session_name == $name)) // {session_name: $name}' 2>/dev/null) || return 1
    rig=$(printf '%s' "$row" | jq -r '.rig // ""') || return 1
    gc bd list ${rig:+--rig "$rig"} --status=in_progress --json --limit=0 | jq -r --argjson s "$row" \
        '[$s.id, $s.session_name, $s.agent_name] as $names
         | [.[] | select(.assignee as $a | ($a // "") != "" and any($names[]; . == $a)) | .id] | join(", ")'
}

# mark NAME [reported] notes that the session was refused now, and reported when
# told so, and saves the state: temp file in the same directory, then rename.
mark() {
    local tmp
    STATE="$(printf '%s' "$STATE" | jq -c --arg k "$1" --arg reported "${2:-}" --argjson now "$NOW" \
        '.[$k].seen = $now | if $reported != "" then .[$k].reported = $now else . end')"
    tmp="$(mktemp "$PACK_STATE_DIR/.unanswered-dialog-state.XXXXXX")"
    printf '%s\n' "$STATE" >"$tmp"
    mv -f "$tmp" "$STATE_FILE"
}

if ! EVENTS="$(gc events --type session.dialog_unanswered --since "$LOOKBACK")"; then
    echo "report-unanswered-dialog: could not read events" >&2
    exit 1
fi
# One row per session, with its latest refusal.
STANDING="$(printf '%s\n' "$EVENTS" | jq -rs '
    map(.payload | select((.session_name // "") != ""))
    | group_by(.session_name) | map(last) | .[] | [.session_name, .reason] | @tsv')"
[ -n "$STANDING" ] || exit 0

NOW="$(date -u +%s)"
# An entry nobody can read is dropped, and its session reported anew.
STATE="$(jq -c --argjson now "$NOW" --argjson forget "$FORGET_SECONDS" '
    with_entries(select((.value | type) == "object" and (.value.seen | type) == "number"
        and (.value.reported | type) == "number" and $now - .value.seen <= $forget))' "$STATE_FILE" 2>/dev/null)" || STATE=""
[ -n "$STATE" ] || STATE='{}'

ESCALATE_SCRIPT="$(resolve_escalate_script)"
SESSIONS=""
FAILED=0
while IFS="$(printf '\t')" read -r name reason; do
    if printf '%s' "$STATE" | jq -e --arg k "$name" --argjson now "$NOW" --argjson remind "$REMIND_SECONDS" \
        'has($k) and $now - .[$k].reported < $remind' >/dev/null; then
        mark "$name"
        continue
    fi
    # The list of sessions is slow on a busy city: read it once, when needed.
    [ -n "$SESSIONS" ] || SESSIONS="$(gc session list --json)" || SESSIONS="unreadable"
    if ! tickets="$(held_tickets "$name")"; then
        tickets="not known, the lookup failed"
    fi
    if ! "$ESCALATE_SCRIPT" --severity HIGH \
        --subject "Session $name stands at a dialog gc could not answer" \
        --message "Session: $name
Ticket: ${tickets:-none in progress}
Refused with: $reason

Messages to this session wait until the dialog is gone. Look at its screen
with: gc session peek $name" </dev/null; then
        echo "report-unanswered-dialog: could not report session $name; the next event tries again" >&2
        FAILED=1
        continue
    fi
    mark "$name" reported
done <<ROWS
$STANDING
ROWS
exit "$FAILED"
