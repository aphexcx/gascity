#!/usr/bin/env bash
# escalate — generic Core escalation hook for deterministic maintenance scripts.
#
# Usage:
#   escalate.sh --subject S [--message M] [--severity SEV]
#               [--incident-key KEY [--fingerprint F]]
#   escalate.sh --resolve-incident KEY
#
# With --incident-key, an incident whose fingerprint (default: the subject and
# message) is unchanged since its last delivered notification is not sent again
# until GC_ESCALATE_REMINDER_SECONDS (default 86400) have passed; the
# suppressed run says so on stdout and exits 0. --resolve-incident KEY forgets
# that incident and sends nothing, so its next occurrence notifies at once.
#
# At most one unread mail of an incident key stands in the recipient's mailbox.
# While one does, the next is held back. Once it is read or archived, a changed
# incident notifies on its next run, and an unchanged one when its reminder is
# due; the copy already read is archived then. A changed incident that was held
# back exits 3, for nothing was sent: a caller that records what it reported
# must not record it yet. To give one order's incidents another reminder
# interval, set GC_ESCALATE_REMINDER_SECONDS in that order's env.
#
# gc asks for no turn when it holds a mail back, and the wake of the mail that
# stands may have failed. So a run that is held back asks an agent for its turn,
# once for a change and once for each reminder interval, as often as it would
# have mailed. Not every held-back run asks: past the interval nothing is mailed
# that would start it again, so each run is due, and an order that runs every
# few minutes would take a turn from the agent every few minutes. A turn gc could
# not ask for does not count, and the next run asks again.
#
# Incident state lives in GC_ESCALATE_INCIDENT_DIR (default
# <city>/.gc/incidents) and is best-effort: when it cannot be read or written,
# the escalation is sent without dedupe.
#
# Packs can override escalation by shipping assets/scripts/escalate.sh and
# placing that pack earlier in GC_ESCALATE_SEARCH_PACKS. An override must accept
# or ignore --incident-key, --fingerprint, and --resolve-incident, and
# --resolve-incident must send nothing.
set -euo pipefail

SUBJECT=""
MESSAGE=""
SEVERITY=""
INCIDENT_KEY=""
FINGERPRINT=""
RESOLVE_KEY=""

while [ "$#" -gt 0 ]; do
    case "$1" in
        --subject)
            [ "$#" -ge 2 ] || { echo "escalate: --subject requires a value" >&2; exit 2; }
            SUBJECT="$2"
            shift 2
            ;;
        --message|-m)
            [ "$#" -ge 2 ] || { echo "escalate: --message requires a value" >&2; exit 2; }
            MESSAGE="$2"
            shift 2
            ;;
        --severity)
            [ "$#" -ge 2 ] || { echo "escalate: --severity requires a value" >&2; exit 2; }
            SEVERITY="$2"
            shift 2
            ;;
        --incident-key)
            [ "$#" -ge 2 ] || { echo "escalate: --incident-key requires a value" >&2; exit 2; }
            INCIDENT_KEY="$2"
            shift 2
            ;;
        --fingerprint)
            [ "$#" -ge 2 ] || { echo "escalate: --fingerprint requires a value" >&2; exit 2; }
            FINGERPRINT="$2"
            shift 2
            ;;
        --resolve-incident)
            [ "$#" -ge 2 ] || { echo "escalate: --resolve-incident requires a value" >&2; exit 2; }
            RESOLVE_KEY="$2"
            shift 2
            ;;
        --)
            shift
            break
            ;;
        *)
            echo "escalate: unknown argument $1" >&2
            exit 2
            ;;
    esac
done

INCIDENT_DIR="${GC_ESCALATE_INCIDENT_DIR:-${GC_CITY_PATH:-${GC_CITY:-.}}/.gc/incidents}"

# incident_state_path prints the state file that records an incident key.
incident_state_path() {
    printf '%s/%s.state' "$INCIDENT_DIR" "$(printf '%s' "$1" | cksum | awk '{print $1}')"
}

if [ -n "$RESOLVE_KEY" ]; then
    RESOLVE_STATE=$(incident_state_path "$RESOLVE_KEY")
    if ! rm -f "$RESOLVE_STATE" 2>/dev/null; then
        echo "escalate: could not clear incident $RESOLVE_KEY at $RESOLVE_STATE; its next occurrence may wait for the reminder interval" >&2
        exit 1
    fi
    exit 0
fi

if [ -z "$SUBJECT" ]; then
    echo "escalate: --subject is required" >&2
    exit 2
fi

if [ -n "$SEVERITY" ] && ! printf '%s' "$SUBJECT" | grep -Eq '\[[^]]+\]$'; then
    SUBJECT="$SUBJECT [$SEVERITY]"
fi

RECIPIENT="${GC_ESCALATION_RECIPIENT:-human}"

# Wake the recipient when it is an agent session. Without this the send writes
# a message bead and emits an event with no subscriber, so a paused agent finds
# the escalation only on a turn boundary it may never reach — which is how a
# maintenance advisory can fire on schedule for a day and reach nobody.
#
# `human` is the exception: it names an operator inbox with no session behind
# it, so there is nothing to wake and the flag would fail against it.
#
# The send is bounded because a wake can outlive the send it follows, and an
# escalation hanging here would stall the maintenance run that raised it. The
# default lets gc's own tries for a busy nudge queue, 40 seconds, run out first.
# Delivery is best-effort either way, so nothing that must survive belongs only
# in this mail.
NOTIFY_ARGS=""
if [ "$RECIPIENT" != "human" ]; then
    NOTIFY_ARGS="--notify"
fi

ESCALATE_SEND_TIMEOUT_SECS="${GC_ESCALATE_SEND_TIMEOUT_SECS:-60}"
case "$ESCALATE_SEND_TIMEOUT_SECS" in
    ''|*[!0-9]*) ESCALATE_SEND_TIMEOUT_SECS=60 ;;
    *[1-9]*) ;;
    *) ESCALATE_SEND_TIMEOUT_SECS=60 ;;
esac
# GC_ESCALATE_NOW_EPOCH pins the clock for tests only. A deployment that sets
# it freezes "now", so an unchanged incident would never be reminded.
NOW_EPOCH="${GC_ESCALATE_NOW_EPOCH:-$(date -u '+%s')}"
REMINDER_SECONDS="${GC_ESCALATE_REMINDER_SECONDS:-86400}"
case "$NOW_EPOCH" in ''|*[!0-9]*) NOW_EPOCH=$(date -u '+%s') ;; esac
case "$REMINDER_SECONDS" in ''|*[!0-9]*) REMINDER_SECONDS=86400 ;; esac

# incident_time prints an epoch as a UTC timestamp (GNU date, then BSD date).
incident_time() {
    date -u -d "@$1" '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null \
        || date -u -r "$1" '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null \
        || printf '@%s' "$1"
}

# bounded_gc runs gc within the send bound, where this host can bound a command.
bounded_gc() {
    if command -v timeout >/dev/null 2>&1; then
        timeout "$ESCALATE_SEND_TIMEOUT_SECS" gc "$@"
    else
        gc "$@"
    fi
}

# A repeat is suppressed only on a readable record of a delivery in the past
# with the same fingerprint; any I/O failure sends the escalation undeduped.
INCIDENT_STATE=""
INCIDENT_FINGERPRINT=""
LAST_FINGERPRINT=""
LAST_NOTIFIED=0
LAST_TURN=""
UNCHANGED=""
if [ -n "$INCIDENT_KEY" ]; then
    INCIDENT_FINGERPRINT=$(printf '%s' "${FINGERPRINT:-$SUBJECT
$MESSAGE}" | cksum | awk '{print $1}')
    if mkdir -p "$INCIDENT_DIR" 2>/dev/null; then
        INCIDENT_STATE=$(incident_state_path "$INCIDENT_KEY")
    else
        echo "escalate: incident state unavailable ($INCIDENT_DIR); sending without dedupe" >&2
    fi
fi
if [ -n "$INCIDENT_STATE" ] && [ -e "$INCIDENT_STATE" ]; then
    if LAST_STATE=$(cat "$INCIDENT_STATE" 2>/dev/null); then
        LAST_FINGERPRINT=$(printf '%s\n' "$LAST_STATE" | sed -n 's/^fingerprint=//p')
        LAST_NOTIFIED=$(printf '%s\n' "$LAST_STATE" | sed -n 's/^notified=//p')
        LAST_TURN=$(printf '%s\n' "$LAST_STATE" | sed -n 's/^turn=//p')
        case "$LAST_NOTIFIED" in ''|*[!0-9]*) LAST_NOTIFIED=0 ;; esac
        if [ "$LAST_NOTIFIED" -gt 0 ] && [ "$INCIDENT_FINGERPRINT" = "$LAST_FINGERPRINT" ]; then
            UNCHANGED=1
        fi
        if [ -n "$UNCHANGED" ] \
            && [ "$NOW_EPOCH" -ge "$LAST_NOTIFIED" ] \
            && [ $((NOW_EPOCH - LAST_NOTIFIED)) -lt "$REMINDER_SECONDS" ]; then
            echo "escalate: incident $INCIDENT_KEY unchanged since $(incident_time "$LAST_NOTIFIED"); next reminder after $(incident_time $((LAST_NOTIFIED + REMINDER_SECONDS)))"
            exit 0
        fi
    else
        echo "escalate: incident state unreadable ($INCIDENT_STATE); sending without dedupe" >&2
    fi
fi

DEDUP_ARGS=()
[ -z "$INCIDENT_KEY" ] || DEDUP_ARGS=(--dedup "$INCIDENT_KEY")

# send_mail sends the escalation and sets send_rc and SEND_OUTPUT.
#
# gc prints "Sent message <id> to <recipient>" once the mail is written and
# before it wakes the recipient, so that line decides what a tripped bound
# cost. The code is captured on the same line: `set -e` is active, so a bare
# call would abort the script before the 124 check below could run.
send_mail() {
    send_rc=0
    # shellcheck disable=SC2086 # NOTIFY_ARGS is a controlled empty-or-one-flag string
    SEND_OUTPUT=$(bounded_gc mail send "$RECIPIENT" $NOTIFY_ARGS -s "$SUBJECT" -m "$MESSAGE" ${DEDUP_ARGS[@]+"${DEDUP_ARGS[@]}"}) || send_rc=$?
    if [ -n "$SEND_OUTPUT" ]; then
        printf '%s\n' "$SEND_OUTPUT"
    fi
    [ "$send_rc" -eq 124 ] || return 0
    case "$SEND_OUTPUT" in
        *"Sent message "*)
            # Only what follows the write overran, the wake or gc's exit, so
            # the escalation landed. Reporting a failure would make a caller
            # retry a message that was delivered.
            echo "escalate: mail to $RECIPIENT sent; gc exceeded ${ESCALATE_SEND_TIMEOUT_SECS}s after sending it and was abandoned" >&2
            send_rc=0
            ;;
        *)
            # gc overran before reporting the write, for example while opening
            # the store, so the mail may not exist. It stays a failure so the
            # next run sends again.
            echo "escalate: mail send to $RECIPIENT exceeded ${ESCALATE_SEND_TIMEOUT_SECS}s before gc reported it sent and was abandoned" >&2
            ;;
    esac
}

# standing_mail prints the id of the earlier mail of this incident that gc held
# this one back for, or nothing.
standing_mail() {
    printf '%s\n' "$SEND_OUTPUT" | sed -n 's/^Suppressed duplicate of \([^ ]*\) to .*/\1/p'
}

# retire_if_read archives mail ID when the recipient has read it. It fails when
# the mail is unread and when gc cannot say, so an unread mail is never removed.
retire_if_read() {
    local unread
    unread=$(bounded_gc mail archive --all-recipients --dedup "$INCIDENT_KEY" --dry-run --json 2>/dev/null) || return 1
    case "$unread" in
        *"\"$1\""*) return 1 ;;
        *'"count":'*) bounded_gc mail archive "$1" >/dev/null 2>&1 ;;
        *) return 1 ;;
    esac
}

# record_incident FINGERPRINT NOTIFIED [TURN] writes the incident's state: what
# was last mailed, when, and "<fingerprint> <epoch>" of the last turn asked for
# since. It fails when the state cannot be written.
record_incident() {
    local tmp="$INCIDENT_STATE.tmp.$$"
    [ -n "$INCIDENT_STATE" ] || return 1
    if ! { printf 'fingerprint=%s\nnotified=%s\nkey=%s\nturn=%s\n' "$1" "$2" "$INCIDENT_KEY" "${3:-}" >"$tmp"; } 2>/dev/null \
        || ! mv -f "$tmp" "$INCIDENT_STATE" 2>/dev/null; then
        rm -f "$tmp" 2>/dev/null || true
        return 1
    fi
}

# ask_for_turn asks for the turn of the agent whose unread mail STANDING held
# this one back. A turn gc could ask for counts for this fingerprint until the
# reminder interval has passed; the next run asks for one it could not. The text
# names what the unread mail reports, which is not this run's subject once the
# incident has changed. gc drops a nudge that still waits once that mail has left
# the mailbox.
ask_for_turn() {
    local mailbox asked text
    mailbox=$(printf '%s\n' "$SEND_OUTPUT" | sed -n 's/^Suppressed duplicate of [^ ]* to \([^ ]*\) .*/\1/p')
    [ "$mailbox" != "human" ] || return 0
    asked="${LAST_TURN##* }"
    case "$asked" in ''|*[!0-9]*) asked=0 ;; esac
    if [ "${LAST_TURN% *}" = "$INCIDENT_FINGERPRINT" ] \
        && [ "$NOW_EPOCH" -ge "$asked" ] \
        && [ $((NOW_EPOCH - asked)) -lt "$REMINDER_SECONDS" ]; then
        return 0
    fi
    if [ -n "$UNCHANGED" ]; then
        text="$SUBJECT is unread: gc mail read $STANDING"
    elif [ -n "$LAST_FINGERPRINT" ]; then
        text="An earlier mail about this incident is unread: gc mail read $STANDING. The incident has changed since then, now: $SUBJECT"
    else
        text="An earlier mail about this incident is unread: gc mail read $STANDING. The incident may have changed since then, now: $SUBJECT"
    fi
    if ! bounded_gc session nudge "$mailbox" "$text" --dedupe-key "$INCIDENT_KEY" --mail "$STANDING" >/dev/null 2>&1; then
        echo "escalate: gc could not request the turn of $mailbox for mail $STANDING; the next run asks again" >&2
        return 0
    fi
    record_incident "$LAST_FINGERPRINT" "$LAST_NOTIFIED" "$INCIDENT_FINGERPRINT $NOW_EPOCH" \
        || echo "escalate: could not record the turn asked of $mailbox; the next run asks again" >&2
}

send_mail
STANDING=$(standing_mail)
if [ -n "$STANDING" ] && retire_if_read "$STANDING"; then
    send_mail
    STANDING=$(standing_mail)
fi
if [ -n "$STANDING" ]; then
    echo "escalate: incident $INCIDENT_KEY not mailed: its mail $STANDING to $RECIPIENT is still unread"
    ask_for_turn
    # The standing mail reported an unchanged incident, but not a changed one.
    [ -n "$UNCHANGED" ] || exit 3
    exit 0
fi

# gc's exit 4 says the mail is stored and only the wake was not requested; gc
# has named the reason on stderr. The escalation landed, as above.
if [ "$send_rc" -eq 4 ]; then
    echo "escalate: mail to $RECIPIENT sent; gc could not request its wake" >&2
    send_rc=0
fi

# Only a delivered escalation is recorded, so a failed send is retried by the
# next run instead of being suppressed for a reminder interval.
if [ "$send_rc" -eq 0 ] && [ -n "$INCIDENT_STATE" ]; then
    if ! record_incident "$INCIDENT_FINGERPRINT" "$NOW_EPOCH"; then
        echo "escalate: could not record incident state at $INCIDENT_STATE; the next run will notify again" >&2
    fi
fi
exit "$send_rc"
