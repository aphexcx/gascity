#!/usr/bin/env bash
# mol-dog-backup — back up every bead scope with `bd backup` and publish the
# backup artifacts offsite.
#
# Deterministic exec order (no LLM, no agent, no wisp). Every bead scope (the
# city and each rig) is reached through `gc bd --city <city> [--rig <rig>]`,
# so bd picks the transport and owns the backup: `bd backup status` says
# whether a destination is registered, `bd backup init` registers one under
# the artifact dir when it is missing, and `bd backup sync` pushes the scope's
# database (all branches, full history) to it. The artifact dir is then
# rsynced to GC_BACKUP_OFFSITE_PATH when that is set. Last, a backup that has
# outgrown its store is replaced by a fresh one (see renew_backup).
set -euo pipefail

PACK_DIR="${GC_PACK_DIR:-$(CDPATH= cd -- "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
: "${GC_CITY_PATH:?GC_CITY_PATH must be set}"
# shellcheck disable=SC1091
. "$PACK_DIR/assets/scripts/_bounded.sh"
# shellcheck disable=SC1091
. "$PACK_DIR/assets/scripts/_notify.sh"

CITY_ABS="$(cd "$GC_CITY_PATH" 2>/dev/null && pwd -P || printf '%s\n' "$GC_CITY_PATH")"
OFFSITE_PATH="${GC_BACKUP_OFFSITE_PATH:-}"
BACKUP_ARTIFACT_DIR="${GC_BACKUP_ARTIFACT_DIR:-$CITY_ABS/.dolt-backup}"
BACKUP_LOCK_FILE="${GC_DOLT_BACKUP_LOCK_FILE:-$CITY_ABS/.gc/runtime/packs/dolt/backup-sync.lock}"
BACKUP_LOCK_WAIT_SECONDS="${GC_DOLT_BACKUP_LOCK_WAIT_SECONDS:-5}"
# Wall-clock bound for one `bd backup sync` attempt, and how many attempts a
# scope gets before it is reported failed.
#
# Retries are here because the sync is a marginal operation rather than a
# reliably-fast one. On a busy city the sql-server serialises the backup
# against live agent traffic, so the same delta that takes single-digit
# seconds against an idle server can land either side of the server's own
# listener.read_timeout_millis ceiling depending on what else is running. A
# single attempt then turns a load spike into a skipped backup, and the next
# chance is a whole interval away.
BACKUP_SYNC_TIMEOUT_SECS="${GC_DOLT_BACKUP_SYNC_TIMEOUT_SECS:-120}"
BACKUP_SYNC_ATTEMPTS="${GC_DOLT_BACKUP_SYNC_ATTEMPTS:-3}"
case "$BACKUP_SYNC_TIMEOUT_SECS" in
    ''|*[!0-9]*) BACKUP_SYNC_TIMEOUT_SECS=120 ;;
    *[1-9]*) ;;
    *) BACKUP_SYNC_TIMEOUT_SECS=120 ;;
esac
case "$BACKUP_SYNC_ATTEMPTS" in
    ''|*[!0-9]*) BACKUP_SYNC_ATTEMPTS=3 ;;
    *[1-9]*) ;;
    *) BACKUP_SYNC_ATTEMPTS=3 ;;
esac
# Bound for the short bd calls (status, init, database lookup).
BACKUP_BD_TIMEOUT_SECS="${GC_DOLT_BACKUP_BD_TIMEOUT_SECS:-60}"
case "$BACKUP_BD_TIMEOUT_SECS" in ''|*[!0-9]*|0) BACKUP_BD_TIMEOUT_SECS=60 ;; esac
# A backup is renewed when its folder is at least RENEW_FACTOR times the size
# of the live store (0 turns renewal off) and not under RENEW_FLOOR_BYTES.
# RENEW_TIMEOUT_SECS bounds all renewals of one run together; raising it may
# require raising the order's own timeout.
RENEW_FACTOR="${GC_DOLT_BACKUP_RENEW_FACTOR:-4}"
RENEW_FLOOR_BYTES="${GC_DOLT_BACKUP_RENEW_FLOOR_BYTES:-1073741824}"
RENEW_TIMEOUT_SECS="${GC_DOLT_BACKUP_RENEW_TIMEOUT_SECS:-1800}"
case "$RENEW_FACTOR" in ''|*[!0-9]*|0?*) RENEW_FACTOR=4 ;; esac
case "$RENEW_FLOOR_BYTES" in ''|*[!0-9]*|0?*) RENEW_FLOOR_BYTES=1073741824 ;; esac
case "$RENEW_TIMEOUT_SECS" in ''|*[!0-9]*|0*) RENEW_TIMEOUT_SECS=1800 ;; esac
# From this many times on, the folder says that the store lost its rows rather
# than that the backup grew: the most seen from growth is 28 times. The old
# backup may then be the last trace of them, so it is never replaced.
RENEW_LOSS_FACTOR=100
# Days a replaced backup stays after the swap. Anything but a whole number of 1
# or more counts as 3. Without its leading zeros 010 is 10 and not 8, and the cap
# keeps a sum with the number from running over.
RENEW_KEEP_DAYS="${GC_DOLT_BACKUP_RENEW_KEEP_DAYS:-3}"
RENEW_KEEP_DAYS="${RENEW_KEEP_DAYS#"${RENEW_KEEP_DAYS%%[!0]*}"}"
case "$RENEW_KEEP_DAYS" in
    ''|*[!0-9]*) RENEW_KEEP_DAYS=3 ;;
    ??????*) RENEW_KEEP_DAYS=99999 ;;
esac
# Free space a renewal leaves untouched.
RENEW_SPARE_KB=1048576
# The slowest rate at which a busy server was seen to write a fresh backup. A
# store that would take longer than one sync may at this rate is not tried: the
# call would only load the server until it is ended.
RENEW_KB_PER_SEC=16384
# What a renewal has beside the backups. The name starts with a dot because the
# health report takes every other folder here for a database.
RENEW_DIR="$BACKUP_ARTIFACT_DIR/.renew"
# Where the order writes down what it says of old backups. The controller drops
# the output of a run that ends with 0, and an unread mail holds the next ones
# back. Not in the artifact dir, which is copied offsite.
OLD_BACKUP_LOG="$CITY_ABS/.gc/runtime/packs/dolt/old-backups.log"

if ! command -v jq >/dev/null 2>&1; then
    echo "backup: jq is required but not found in PATH" >&2
    exit 1
fi

# ── typed skipped/partial outcome (see core order_outcome.sh) ────────────────
OUTCOME_SCOPES_JSON="[]"
outcome_scope_skipped() {
    OUTCOME_SCOPES_JSON=$(printf '%s' "$OUTCOME_SCOPES_JSON" |
        jq -c --arg scope "$1" --arg reason "$2" '. + [{scope: $scope, reason: $reason}]')
}
outcome_write() {
    local kind="$1"
    local reason="$2"
    [ -n "${GC_ORDER_OUTCOME_FILE:-}" ] || return 0
    jq -n -c --arg outcome "$kind" --arg reason "$reason" --argjson scopes "$OUTCOME_SCOPES_JSON" \
        '{outcome: $outcome, reason: $reason, scopes: $scopes}' >"$GC_ORDER_OUTCOME_FILE"
}

# ── bead scopes through gc bd ────────────────────────────────────────────────
SCOPE_RIG=""
scope_bd() {
    if [ -n "$SCOPE_RIG" ]; then
        (cd "$CITY_ABS" && gc bd --city "$CITY_ABS" --rig "$SCOPE_RIG" "$@")
    else
        (cd "$CITY_ABS" && gc bd --city "$CITY_ABS" "$@")
    fi
}

scope_bd_bounded() {
    local secs="$1"
    shift
    if [ -n "$SCOPE_RIG" ]; then
        (cd "$CITY_ABS" && run_bounded "$secs" gc bd --city "$CITY_ABS" --rig "$SCOPE_RIG" "$@")
    else
        (cd "$CITY_ABS" && run_bounded "$secs" gc bd --city "$CITY_ABS" "$@")
    fi
}

# usable_database_name accepts a name that is safe as the name of a folder. In
# other locales bash 3.2 has letters with accents between a and z.
usable_database_name() (
    LC_ALL=C
    case "$1" in
        '' | -* | *[!A-Za-z0-9_-]*) return 1 ;;
    esac
)

scope_database() {
    local out
    local db
    local err_file
    err_file=$(mktemp)
    out=$(scope_bd_bounded "$BACKUP_BD_TIMEOUT_SECS" sql --csv "SELECT DATABASE()" 2>"$err_file") || {
        printf '%s %s' "$(cat "$err_file" 2>/dev/null)" "$out"
        rm -f "$err_file"
        return 1
    }
    rm -f "$err_file"
    db=$(printf '%s\n' "$out" | tail -n 1 | tr -d '\r')
    usable_database_name "$db" || {
        printf 'bd reported an unusable database name: %s' "$db"
        return 1
    }
    printf '%s' "$db"
}

same_path() {
    local left="$1"
    local right="$2"
    [ "$left" = "$right" ] && return 0
    [ "$(cd "$left" 2>/dev/null && pwd -P)" = "$(cd "$right" 2>/dev/null && pwd -P)" ] &&
        [ -n "$(cd "$left" 2>/dev/null && pwd -P)" ]
}

append_failed_db() {
    FAILED=$((FAILED + 1))
    if [ -n "$FAILED_DBS" ]; then
        FAILED_DBS="$FAILED_DBS, $1"
    else
        FAILED_DBS="$1"
    fi
}

# append_failed_detail is the only writer of FAILED_DETAILS, so every
# diagnostic that reaches the escalation passes through redact_credentials.
append_failed_detail() {
    local detail_text
    detail_text=$(printf '%s' "$2" | redact_credentials)
    [ -n "$detail_text" ] || detail_text="no diagnostic output"
    FAILED_DETAILS="$FAILED_DETAILS
  $1: $detail_text"
}

one_line() {
    tr '\n' ' ' <"$1" | sed 's/[[:space:]]\{1,\}/ /g; s/^ //; s/ $//'
}

# redact_credentials joins stdin onto one line and redacts the credential
# shapes bd and its transports print: URL userinfo up to its last @ (so an
# unescaped @ in a password stays hidden), JSON keys naming a password,
# token, secret, API key, or authorization (prefixed or not), the same names
# as key=value or key: value (spaces allowed around the separator, quoted
# values whole), --flags ending in those names, and an Authorization value
# with or without its scheme. It is idempotent, so a detail redacted twice
# reads the same.
redact_credentials() {
    local key='([Pp][Aa][Ss][Ss]([Ww][Oo][Rr][Dd]|[Ww][Dd])|[Tt][Oo][Kk][Ee][Nn]|[Ss][Ee][Cc][Rr][Ee][Tt]|[Aa][Pp][Ii][_-]?[Kk][Ee][Yy])[A-Za-z0-9_-]*'
    local auth='[Aa][Uu][Tt][Hh][Oo][Rr][Ii][Zz][Aa][Tt][Ii][Oo][Nn]'
    local dq='"([^"\\]|\\.)*"'
    local sq="'[^']*'"
    local word='[^[:space:],;]+'
    tr '\n' ' ' | sed -E \
        -e 's#([[:alpha:]][[:alnum:]+.-]*://)[^/?[:space:]]*@#\1[redacted]@#g' \
        -e "s/(\"[A-Za-z0-9_-]*($key|$auth)\"[[:space:]]*:[[:space:]]*)($dq|[^[:space:],;}]+)/\\1\"[redacted]\"/g" \
        -e "s/(${auth}[[:space:]]*[=:][[:space:]]*)($dq|$sq|([A-Za-z][A-Za-z0-9-]*[[:space:]]+)?$word)/\\1[redacted]/g" \
        -e "s/(${key}[[:space:]]*[=:][[:space:]]*)($dq|$sq|$word)/\\1[redacted]/g" \
        -e "s/(--[A-Za-z0-9-]*${key}[[:space:]]+)($dq|$sq|$word)/\\1[redacted]/g" \
        -e 's/[[:space:]]+/ /g; s/^ //; s/ $//'
}

classify_sync_failure() {
    local classify_rc="$1"
    local classify_err_file="$2"
    local classify_stderr=""
    if [ -s "$classify_err_file" ]; then
        classify_stderr=$(redact_credentials <"$classify_err_file" | cut -c1-2000)
    fi

    if [ "$classify_rc" -eq 124 ]; then
        printf 'timed out after %ss (raise GC_DOLT_BACKUP_SYNC_TIMEOUT_SECS)' "$BACKUP_SYNC_TIMEOUT_SECS"
        return
    fi
    case "$classify_stderr" in
        *"connection was closed"*|*"row read wait bigger than connection timeout"*)
            printf 'exit %s: %s — the sql-server ended the operation at its listener.read_timeout_millis ceiling; the backup outran it under live load, so raise that ceiling for this city or reduce contention during the backup window' \
                "$classify_rc" "$classify_stderr"
            return
            ;;
    esac
    if [ -n "$classify_stderr" ]; then
        printf 'exit %s: %s' "$classify_rc" "$classify_stderr"
    else
        printf 'exit %s: no diagnostic output' "$classify_rc"
    fi
}

# backup_unsupported reports whether bd refused backup for this scope's
# transport (bd v1.3.0 refuses `bd backup` on the proxied-server path with the
# typed code proxy.backup.unsupported).
backup_unsupported() {
    grep -q '"proxy\.backup\.unsupported"\|not supported in proxied-server mode' "$1" 2>/dev/null
}

# ensure_backup_destination registers <artifact-dir>/<db> as the scope's bd
# backup destination when bd reports none. An existing destination is left
# alone (operators may point it elsewhere). Prints a diagnostic and returns 1
# on failure, 2 when bd refuses backup for the scope.
ensure_backup_destination() {
    local db="$1"
    local err_file
    local status
    local url

    err_file=$(mktemp)
    if ! status=$(scope_bd_bounded "$BACKUP_BD_TIMEOUT_SECS" backup status --json 2>"$err_file"); then
        printf '%s\n' "$status" >>"$err_file"
        if backup_unsupported "$err_file"; then
            rm -f "$err_file"
            return 2
        fi
        printf 'backup status failed: %s' "$(one_line "$err_file")"
        rm -f "$err_file"
        return 1
    fi
    if [ "$(printf '%s' "$status" | jq -r '.dolt.configured // false' 2>/dev/null)" = "true" ]; then
        rm -f "$err_file"
        return 0
    fi
    url="file://$BACKUP_ARTIFACT_DIR/$db"
    mkdir -p "$BACKUP_ARTIFACT_DIR/$db"
    if ! scope_bd_bounded "$BACKUP_BD_TIMEOUT_SECS" backup init "$url" --json >/dev/null 2>"$err_file"; then
        if backup_unsupported "$err_file"; then
            rm -f "$err_file"
            return 2
        fi
        printf 'backup init failed: %s' "$(one_line "$err_file")"
        rm -f "$err_file"
        return 1
    fi
    rm -f "$err_file"
    echo "backup: $SCOPE_LABEL: auto-configured missing backup destination -> $url" >&2
}

sync_scope() {
    local sync_err_tmp
    local sync_attempt=1
    local sync_rc
    local sync_detail=""
    local first_sync_detail=""

    sync_err_tmp=$(mktemp) || {
        printf 'cannot create temp file for sync diagnostics'
        return 1
    }
    while [ "$sync_attempt" -le "$BACKUP_SYNC_ATTEMPTS" ]; do
        sync_rc=0
        scope_bd_bounded "$BACKUP_SYNC_TIMEOUT_SECS" backup sync --json >/dev/null 2>"$sync_err_tmp" || sync_rc=$?
        if [ "$sync_rc" -eq 0 ]; then
            if [ "$sync_attempt" -gt 1 ]; then
                echo "backup: $SCOPE_LABEL: succeeded on attempt $sync_attempt/$BACKUP_SYNC_ATTEMPTS" >&2
            fi
            rm -f "$sync_err_tmp"
            return 0
        fi
        sync_detail=$(classify_sync_failure "$sync_rc" "$sync_err_tmp")
        if [ -z "$first_sync_detail" ]; then
            first_sync_detail="$sync_detail"
        fi
        echo "backup: $SCOPE_LABEL: attempt $sync_attempt/$BACKUP_SYNC_ATTEMPTS failed — $sync_detail" >&2
        sync_attempt=$((sync_attempt + 1))
    done
    rm -f "$sync_err_tmp"
    printf '%s' "$first_sync_detail"
    return 1
}

# ── renewal: a fresh backup in place of one that has outgrown its store ──────
#
# A sync only adds. What the store has dropped since stays in the backup, and
# the backup's manifest goes on naming it, so Dolt's own prune
# (--prune-with-grace-period) keeps it too; besides, that prune passes over a
# folder that was written to within its grace, as every sync does. Only a new
# backup is small again.
#
# Under the lock the order already holds, a renewal makes a whole new backup in
# $RENEW_DIR/fresh-<db>, proves it by a restore in $RENEW_DIR/proof-<db>, writes
# the time into $RENEW_DIR/swapped-<db>, and lets the two change names: the old
# backup becomes $RENEW_DIR/old-<db>. A store may have lost rows that nobody has
# missed yet, and the old backup is the last place to get them from. So it goes
# only when RENEW_KEEP_DAYS have passed since that time and an ordinary sync has
# just landed in the new one, never earlier, also when the disk is short. A run
# can be killed at any point: the next one puts things right before anything else.

# link_aside prints the first link at or in $RENEW_DIR. No renewal makes one, but
# somebody short of disk may move an old backup, or all of them, and leave one.
# What is removed through a link is gone where it leads, and a rename through one
# can be a copy onto another disk, which a kill leaves half done. So while there is
# a link, nothing there is moved or deleted and nothing is renewed.
link_aside() {
    local left

    for left in "$RENEW_DIR" "$RENEW_DIR"/*; do
        if [ -L "$left" ]; then
            printf '%s' "$left"
            return 0
        fi
    done
    return 1
}

# remove_backup deletes a backup folder, its manifest first: a folder that is
# half gone must never pass for a backup.
remove_backup() {
    rm -f -- "$1/manifest" && rm -rf -- "$1"
}

# whole_time TEXT accepts a count of seconds with all ten digits, as every moment
# from 2001 to 2286 has. Half a time, or a clock that was never set, has fewer.
whole_time() {
    case "$1" in
        [1-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]) ;;
        *) return 1 ;;
    esac
}

# write_swap_time DB writes down that the two backups change names now. The file
# gets its name only when it is whole.
write_swap_time() {
    local now

    now=$(date +%s) && whole_time "$now" || return 1
    printf '%s\n' "$now" >"$RENEW_DIR/swapping-$1" || return 1
    [ "$(cat "$RENEW_DIR/swapping-$1")" = "$now" ] || return 1
    mv -f -- "$RENEW_DIR/swapping-$1" "$RENEW_DIR/swapped-$1"
}

# old_backup_is_over DB says until when the old backup stays, and succeeds when
# that day has passed. It goes by the time the swap wrote down, never by the
# dates of the files. Without a whole time that has passed, the old backup stays.
old_backup_is_over() {
    local file="$RENEW_DIR/swapped-$1"
    local link
    local swapped
    local now
    local over

    if link=$(link_aside); then
        printf 'The backup job does not delete it, because of the link at %s.' "$link"
        return 1
    elif [ ! -e "$file" ]; then
        printf 'The backup job does not delete it, because %s is missing.' "$file"
        return 1
    elif ! swapped=$(cat "$file" 2>/dev/null) || ! whole_time "$swapped"; then
        printf 'The backup job does not delete it, because %s cannot be read as a time.' "$file"
        return 1
    fi
    now=$(date +%s) && whole_time "$now" || now=0
    if [ "$swapped" -gt "$now" ]; then
        printf 'The backup job does not delete it, because the time in %s lies in the future.' "$file"
        return 1
    fi
    over=$((swapped + RENEW_KEEP_DAYS * 86400))
    if [ "$now" -ge "$over" ]; then
        printf 'Its time ended on %s: the backup job deletes it by itself after the next sync that lands in the new backup.' "$(utc_time "$over")"
        return 0
    fi
    printf 'The backup job keeps it until %s, and deletes it by itself after the first sync that works from then on.' "$(utc_time "$over")"
    return 1
}

# utc_time SECONDS prints a moment as a date. The options of date for this
# differ between systems.
utc_time() {
    jq -rn --argjson at "$1" '$at | todate'
}

# report_old_backups says of every old backup that is still there where it lies,
# how big it is and until when it stays. It also goes into the mail about a
# failed sync, to somebody who may be short of disk, so it invites nobody to
# delete anything.
report_old_backups() {
    local old
    local db
    local kb
    local found=""

    for old in "$RENEW_DIR"/old-*; do
        db="${old##*/old-}"
        [ -d "$old" ] || continue
        usable_database_name "$db" || continue
        found=1
        kb=$(folder_kb "$old/.") || kb="an unknown number of" # with the dot also behind a link
        printf '%s: the old backup is at %s (%s KB). %s\n' "$db" "$old" "$kb" "$(old_backup_is_over "$db")"
    done
    [ -z "$found" ] || echo "If the disk is full, write to the people who run this city for you before you delete it; never delete the other folder."
}

# record_old_backups adds the time and what report_old_backups says as an entry to
# $OLD_BACKUP_LOG, unless the last entry there says the same. So the log grows with
# a change and not with every run, and its word outlives the old backup.
record_old_backups() {
    local said
    local lines

    said=$(report_old_backups)
    [ -n "$said" ] || return 0
    lines=$(printf 'time\n%s\n' "$said" | wc -l)
    case "$(tail -n "$((lines))" "$OLD_BACKUP_LOG" 2>/dev/null)" in
        ????-??-??T??:??:??Z$'\n'"$said") return 0 ;;
    esac
    { mkdir -p "$(dirname "$OLD_BACKUP_LOG")" &&
        printf '%s\n%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$said" >>"$OLD_BACKUP_LOG"; } 2>/dev/null ||
        echo "backup: cannot write to $OLD_BACKUP_LOG what is said here of old backups" >&2
}

# settle_renewal DB clears away what an unfinished renewal has left, and gives
# the old backup its name back when the run ended between the two renames. A
# time stays only as long as the old backup it belongs to.
settle_renewal() {
    local db="$1"
    local current="$BACKUP_ARTIFACT_DIR/$1"

    [ -d "$RENEW_DIR" ] || return 0
    if link_aside >/dev/null; then return 0; fi
    if [ ! -f "$current/manifest" ] && [ -f "$RENEW_DIR/old-$db/manifest" ]; then
        # An empty folder in its place is this order's own. Pieces are not deleted.
        [ ! -e "$current" ] || rmdir -- "$current" || return 1
        mv -- "$RENEW_DIR/old-$db" "$current" || return 1
        echo "backup: $db: a renewal was cut off; the old backup is back in its place" >&2
    fi
    remove_backup "$RENEW_DIR/fresh-$db" || return 1
    rm -rf -- "$RENEW_DIR/proof-$db" || return 1
    rm -f -- "$RENEW_DIR/swapping-$db" || return 1
    [ -e "$RENEW_DIR/old-$db" ] || rm -f -- "$RENEW_DIR/swapped-$db" || return 1
    rmdir "$RENEW_DIR" 2>/dev/null || true
}

# settle_all_renewals goes by the names in $RENEW_DIR alone. Whether a store can
# be reached, or is part of this run, must not decide whether its backup has its
# name. A name that no renewal gives, made by a hand or a script, is passed over:
# taken for a database, an empty one would stand for all backups together.
settle_all_renewals() {
    local left
    local db

    if left=$(link_aside); then
        echo "backup: a link is at $left: no renewal made it, so nothing in $RENEW_DIR is moved or deleted while it is there" >&2
        return 0
    fi
    for left in "$RENEW_DIR"/*; do
        [ -e "$left" ] || continue
        db="${left##*/}"
        case "$db" in
            old-* | fresh-* | proof-* | swapped-* | swapping-*) db="${db#*-}" ;;
            *) db="" ;;
        esac
        if ! usable_database_name "$db"; then
            echo "backup: passed over $left: no renewal made it, so nothing is moved or deleted for it" >&2
            continue
        fi
        settle_renewal "$db" || echo "backup: $db: cannot tidy up after a renewal in $RENEW_DIR" >&2
    done
}

# backup_is_aside reports whether an old backup is still without its name. A link,
# or a folder with a name that no renewal gives, does not count: it would hold up
# the offsite copy of every backup until somebody takes it away.
backup_is_aside() {
    local old
    local db

    for old in "$RENEW_DIR"/old-*; do
        db="${old##*/old-}"
        [ -f "$old/manifest" ] || continue
        [ ! -L "$old" ] || continue
        usable_database_name "$db" || continue
        [ -f "$BACKUP_ARTIFACT_DIR/$db/manifest" ] || return 0
    done
    return 1
}

# drop_old_backup DB removes the backup a renewal has replaced, once it has had
# its days. Call it only after an ordinary sync has succeeded. The time is left to
# settle_renewal, so that a removal that is cut off goes on in the next run.
drop_old_backup() {
    local db="$1"
    local status

    [ -d "$RENEW_DIR/old-$db" ] || return 0
    [ -f "$BACKUP_ARTIFACT_DIR/$db/manifest" ] || return 0
    old_backup_is_over "$db" >/dev/null || return 0
    status=$(backup_status) || return 1
    syncs_into_artifact_dir "$db" "$status" || return 0
    remove_backup "$RENEW_DIR/old-$db" || return 1
    echo "backup: $SCOPE_LABEL ($db): the sync landed in the renewed backup, and $RENEW_KEEP_DAYS days have passed since the renewal; the old one is removed"
}

backup_status() {
    scope_bd_bounded "$BACKUP_BD_TIMEOUT_SECS" backup status --json 2>/dev/null
}

# syncs_into_artifact_dir DB STATUS reports whether the scope's registered
# destination is this run's folder. Operators may point it elsewhere.
syncs_into_artifact_dir() {
    printf '%s' "$2" | jq -e --arg url "file://$BACKUP_ARTIFACT_DIR/$1" \
        '.dolt | .configured and .backup_url == $url' >/dev/null 2>&1
}

folder_kb() {
    local kb
    kb=$(du -sk "$1" 2>/dev/null) || return 1
    printf '%s' "${kb%%[!0-9]*}"
}

# bd_store_bytes STATUS prints the size bd reports for a store it owns, and
# nothing for one on the managed server.
bd_store_bytes() {
    printf '%s' "$1" | jq -r '.database_size.bytes // empty' 2>/dev/null
}

# live_store_kb DB STATUS prints the size of the live store: bd's own figure
# where bd owns the store, else the folder in the managed data dir, if that
# store is the one registered with this backup.
live_store_kb() {
    local store="${GC_DOLT_DATA_DIR:-$CITY_ABS/.beads/dolt}/$1/.dolt"
    local bytes

    bytes=$(bd_store_bytes "$2") || return 1
    if [ -n "$bytes" ]; then
        printf '%s' "$((bytes / 1024 + 1))"
        return 0
    fi
    jq -e --arg url "file://$BACKUP_ARTIFACT_DIR/$1" 'any(.backups[]?; .url == $url)' \
        "$store/repo_state.json" >/dev/null 2>&1 || return 1
    folder_kb "$store/noms"
}

# STORE_STATE_SQL lists every branch with its commit and every table with the
# hash of its rows, committed or not.
STORE_STATE_SQL="SELECT 'branch', name, hash FROM dolt_branches UNION ALL
SELECT 'table', table_name, DOLT_HASHOF_TABLE(table_name) FROM information_schema.tables
WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'"

live_state() {
    scope_bd_bounded "$BACKUP_BD_TIMEOUT_SECS" sql --csv "$STORE_STATE_SQL" 2>/dev/null | tail -n +2 | tr -d '\r'
}

# proof_dolt PROOF DIR ARGS... runs dolt in DIR on its own: no server and no
# configuration but what is in PROOF. It yields to the live city beside it.
proof_dolt() {
    local proof="$1"
    local dir="$2"
    local left=$((RENEW_DEADLINE - SECONDS))
    shift 2

    [ "$left" -gt 0 ] || return 124
    (cd "$dir" && HOME="$proof" DOLT_ROOT_PATH="$proof" DOLT_DISABLE_EVENT_FLUSH=1 run_bounded "$left" nice -n 10 dolt "$@")
}

# proof_failed STEP RC OUTPUT says why a step of the proof failed.
proof_failed() {
    if [ "$2" -eq 124 ]; then
        printf '%s ran out of the %ss that all renewals of a run have (raise GC_DOLT_BACKUP_RENEW_TIMEOUT_SECS)' "$1" "$RENEW_TIMEOUT_SECS"
    else
        printf '%s failed: exit %s: %s' "$1" "$2" "$(printf '%s' "$3" | tail -c 500 | redact_credentials)"
    fi
}

# managed_dolt_sql DB SQL runs one statement on the managed server through
# Dolt's own client. runtime.sh finds the server, and ends the subshell when
# there is none.
managed_dolt_sql() (
    # shellcheck disable=SC1091
    . "$PACK_DIR/assets/scripts/runtime.sh" >&2
    DOLT_CLI_PASSWORD="${GC_DOLT_PASSWORD:-}" run_bounded "$BACKUP_SYNC_TIMEOUT_SECS" \
        dolt --host "${GC_DOLT_HOST:-127.0.0.1}" --port "$GC_DOLT_PORT" --user "${GC_DOLT_USER:-root}" --no-tls \
        --use-db "$1" sql -q "$2"
)

# take_fresh_backup DB STATUS FRESH makes a whole new backup of the store. It
# asks bd only where bd owns the store: on a managed server bd ends every plain
# SQL call after ten seconds, and before bd 1.4 nothing lifts that limit.
take_fresh_backup() {
    local db="$1"
    local status="$2"
    local fresh="$3"
    local call="CALL DOLT_BACKUP('sync-url', 'file://$fresh')"
    local err_file
    local rc=0

    err_file=$(mktemp) || return 1
    if [ -n "$(bd_store_bytes "$status")" ]; then
        scope_bd_bounded "$BACKUP_SYNC_TIMEOUT_SECS" sql "$call" >/dev/null 2>"$err_file" || rc=$?
    else
        managed_dolt_sql "$db" "$call" >/dev/null 2>"$err_file" || rc=$?
    fi
    if [ "$rc" -ne 0 ]; then
        printf 'the fresh backup failed: %s' "$(classify_sync_failure "$rc" "$err_file")"
    elif [ ! -f "$fresh/manifest" ]; then
        printf 'the fresh backup has no manifest: %s' "$(redact_credentials <"$err_file" | cut -c1-500)"
        rc=1
    fi
    rm -f "$err_file"
    return "$rc"
}

# prove_fresh_backup FRESH PROOF BEFORE AFTER restores the fresh backup, has
# Dolt check every piece of it, and compares it with the live store as it was
# just before and just after the backup was made. What the store did not change
# in between must be the same in the restore. A branch that moved must hold the
# commit it had before, and a table that changed must be there.
prove_fresh_backup() {
    local fresh="$1"
    local proof="$2"
    local before="$3"
    local after="$4"
    local restored="$proof/restored"
    local out
    local state
    local kind
    local name
    local hash

    mkdir -p "$proof" || {
        printf 'cannot create the folder for the restore'
        return 1
    }
    # A restore begins with a commit of its own, which needs an author.
    out=$(proof_dolt "$proof" "$proof" config --global --add user.name backup 2>&1 &&
        proof_dolt "$proof" "$proof" config --global --add user.email backup@localhost 2>&1) || {
        proof_failed 'the setup of dolt for the restore' "$?" "$out"
        return 1
    }
    out=$(proof_dolt "$proof" "$proof" backup restore "file://$fresh" restored 2>&1) || {
        proof_failed 'the restore of the fresh backup' "$?" "$out"
        return 1
    }
    out=$(proof_dolt "$proof" "$restored" fsck --quiet 2>&1) || {
        proof_failed "Dolt's check of the restored backup" "$?" "$out"
        return 1
    }
    state=$(proof_dolt "$proof" "$restored" sql -r csv -q "$STORE_STATE_SQL" 2>/dev/null | tr -d '\r') || {
        printf 'the restored backup does not answer'
        return 1
    }
    while IFS=, read -r kind name hash; do
        if grep -qxF "$kind,$name,$hash" <<<"$state"; then
            continue
        elif grep -qxF "$kind,$name,$hash" <<<"$after"; then
            printf 'the restored backup differs from the store in %s %s' "$kind" "$name"
            return 1
        elif ! grep -qF "$kind,$name," <<<"$after"; then
            continue # dropped while the backup was made
        elif ! grep -qF "$kind,$name," <<<"$state"; then
            printf 'the restored backup lacks %s %s' "$kind" "$name"
            return 1
        elif [ "$kind" = branch ] && [ "$(proof_dolt "$proof" "$restored" sql -r csv -q \
            "SELECT COUNT(*) FROM DOLT_LOG('$name') WHERE commit_hash = '$hash'" 2>/dev/null </dev/null | tail -n 1)" != 1 ]; then
            printf 'the restored backup lacks commit %s of branch %s' "$hash" "$name"
            return 1
        fi
    done <<<"$before"
}

# renew_backup DB replaces the database's backup when its folder has outgrown
# the live store. It prints what it did, or why it could not. Returns 1 when
# there is nothing to renew and 2 when the old backup had to stay.
renew_backup() {
    local db="$1"
    local current="$BACKUP_ARTIFACT_DIR/$1"
    local fresh="$RENEW_DIR/fresh-$1"
    local proof="$RENEW_DIR/proof-$1"
    local old="$RENEW_DIR/old-$1"
    local status
    local backup_kb
    local store_kb
    local fresh_kb
    local link
    local need_kb
    local free_kb
    local before
    local after

    [ "$RENEW_FACTOR" -gt 0 ] && [ -f "$current/manifest" ] || return 1
    backup_kb=$(folder_kb "$current") || return 1
    [ "$((backup_kb * 1024))" -ge "$RENEW_FLOOR_BYTES" ] || return 1
    status=$(backup_status) || {
        printf 'bd backup status failed'
        return 2
    }
    syncs_into_artifact_dir "$db" "$status" || return 1
    store_kb=$(live_store_kb "$db" "$status") || {
        printf 'the size of the live store is unknown'
        return 2
    }
    [ "$store_kb" -gt 0 ] && [ "$backup_kb" -ge "$((store_kb * RENEW_FACTOR))" ] || return 1

    if [ "$backup_kb" -ge "$((store_kb * RENEW_LOSS_FACTOR))" ]; then
        printf 'the backup is %s KB for a store of only %s KB, which looks like a store that lost its rows (if it is right, move %s away: the next sync makes a new one)' \
            "$backup_kb" "$store_kb" "$current"
        return 2
    fi
    if link=$(link_aside); then
        printf 'a link that no renewal made is at %s' "$link"
        return 2
    fi
    if [ -e "$old" ]; then
        printf 'the backup before this one is still at %s' "$old"
        return 2
    fi
    # A folder with the name of the time would take the file in.
    if [ -e "$fresh" ] || [ -e "$proof" ] || [ -d "$RENEW_DIR/swapping-$db" ] || [ -d "$RENEW_DIR/swapped-$db" ]; then
        printf 'an unfinished renewal is still in %s' "$RENEW_DIR"
        return 2
    fi
    if [ "$((store_kb / RENEW_KB_PER_SEC))" -ge "$BACKUP_SYNC_TIMEOUT_SECS" ]; then
        printf 'the backup is %s KB for a store of %s KB, but a fresh one may take longer than the %ss one call has (raise the server'"'"'s listener.read_timeout_millis and GC_DOLT_BACKUP_SYNC_TIMEOUT_SECS)' \
            "$backup_kb" "$store_kb" "$BACKUP_SYNC_TIMEOUT_SECS"
        return 2
    fi
    # The fresh backup, its restore, and the copy the server makes of its
    # journal on the way: each is at most as big as the store.
    need_kb=$((3 * store_kb + RENEW_SPARE_KB))
    # The figure before the percentage: a file system's name can hold spaces.
    free_kb=$(df -Pk "$BACKUP_ARTIFACT_DIR" | awk 'NR == 2 { for (i = 2; i <= NF; i++) if ($i ~ /^[0-9]+%$/) { print $(i - 1); exit } }') || free_kb=""
    case "$free_kb" in
        ''|*[!0-9]*)
            printf 'the free space cannot be read'
            return 2
            ;;
    esac
    if [ "$free_kb" -lt "$need_kb" ]; then
        printf 'the backup is %s KB for a store of %s KB, but only %s KB are free and a fresh one needs %s KB' \
            "$backup_kb" "$store_kb" "$free_kb" "$need_kb"
        return 2
    fi

    if [ "$SECONDS" -ge "$RENEW_DEADLINE" ]; then
        printf 'no time is left in this run'
        return 2
    fi
    if ! command -v dolt >/dev/null 2>&1; then
        printf 'dolt is not in PATH, so a fresh backup could not be proven'
        return 2
    fi

    mkdir -p "$RENEW_DIR" || {
        printf 'cannot create %s' "$RENEW_DIR"
        return 2
    }
    before=$(live_state) && [ -n "$before" ] || {
        printf 'the live store does not say what it holds'
        return 2
    }
    take_fresh_backup "$db" "$status" "$fresh" || return 2
    after=$(live_state) && [ -n "$after" ] || {
        printf 'the live store does not say what it holds'
        return 2
    }
    prove_fresh_backup "$fresh" "$proof" "$before" "$after" || return 2
    fresh_kb=$(folder_kb "$fresh") || {
        printf 'the fresh backup cannot be measured'
        return 2
    }
    if [ "$((fresh_kb * 2))" -gt "$backup_kb" ]; then
        printf 'the fresh backup is %s KB and the old one %s KB: not worth the change' "$fresh_kb" "$backup_kb"
        return 2
    fi

    # Before the first rename: an old backup without a time would never go.
    write_swap_time "$db" || {
        printf 'the time of the swap cannot be written down'
        return 2
    }
    mv -- "$current" "$old" || {
        printf 'the old backup could not be renamed'
        return 2
    }
    if ! mv -- "$fresh" "$current" || [ ! -f "$current/manifest" ]; then
        printf 'the fresh backup could not take its place'
        return 2
    fi
    printf 'renewed from %s KB to %s KB for a store of %s KB' "$backup_kb" "$fresh_kb" "$store_kb"
}

acquire_backup_lock() {
    case "$BACKUP_LOCK_WAIT_SECONDS" in
        ''|*[!0-9]*) BACKUP_LOCK_WAIT_SECONDS=5 ;;
    esac
    if ! command -v flock >/dev/null 2>&1; then
        SUMMARY="backup — flock-missing"
        dolt_escalate \
            "Dolt backup: flock missing for backup sync [HIGH]" \
            "Skipping backup sync because flock is unavailable; concurrent backup syncs can overload the sql-server." \
            "dolt-backup:flock-missing" "missing" \
            2>/dev/null || true
        dolt_notify_done "$SUMMARY"
        echo "backup: $SUMMARY"
        exit 1
    fi

    mkdir -p "$(dirname "$BACKUP_LOCK_FILE")"
    exec 9>"$BACKUP_LOCK_FILE"
    if ! flock -w "$BACKUP_LOCK_WAIT_SECONDS" 9; then
        SUMMARY="backup — skipped: already running"
        dolt_notify_done "$SUMMARY"
        echo "backup: $SUMMARY"
        exit 0
    fi
}

acquire_backup_lock
settle_all_renewals
# Before the syncs, because one that works may remove an old backup. None does
# beside a link, and what a link leads to may not answer.
link_aside >/dev/null || record_old_backups

# GC_BACKUP_DATABASES optionally limits the run to the named scope databases
# (comma separated).
DATABASE_FILTER=""
if [ -n "${GC_BACKUP_DATABASES:-}" ]; then
    DATABASE_FILTER=$(printf '%s\n' "$GC_BACKUP_DATABASES" | tr ',' '\n' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//' | grep -v '^$' || true)
fi
database_selected() {
    [ -z "$DATABASE_FILTER" ] && return 0
    printf '%s\n' "$DATABASE_FILTER" | grep -qxF "$1"
}

SCOPE_SPECS="city"
if RIG_LIST=$(cd "$CITY_ABS" && run_bounded "$BACKUP_BD_TIMEOUT_SECS" gc rig list --json 2>/dev/null); then
    while IFS= read -r rig_name; do
        [ -n "$rig_name" ] || continue
        SCOPE_SPECS="$SCOPE_SPECS
rig $rig_name"
    done < <(printf '%s\n' "$RIG_LIST" | jq -r '.rigs[]? | select((.hq // false) == false) | .name // empty' 2>/dev/null)
else
    echo "backup: gc rig list failed; backing up the city scope only" >&2
    outcome_scope_skipped "rigs" "rig list unavailable"
fi

TOTAL=0
SYNCED=0
FAILED=0
UNSUPPORTED=0
FAILED_DBS=""
FAILED_DETAILS=""
VISITED_DBS=""
SYNCED_DBS=""

while IFS= read -r SCOPE_SPEC; do
    [ -n "$SCOPE_SPEC" ] || continue
    SCOPE_RIG=""
    SCOPE_LABEL="city"
    case "$SCOPE_SPEC" in
        "rig "*)
            SCOPE_RIG="${SCOPE_SPEC#rig }"
            SCOPE_LABEL="rig:$SCOPE_RIG"
            ;;
    esac
    if ! db=$(scope_database); then
        case "$db" in
            *"only supported for bd-backed beads providers"*)
                # Not a bd store (file- or exec-backed): nothing to back up here.
                echo "backup: $SCOPE_LABEL is not a bd bead store; skipped" >&2
                outcome_scope_skipped "$SCOPE_LABEL" "not a bd bead store"
                continue
                ;;
        esac
        TOTAL=$((TOTAL + 1))
        append_failed_db "$SCOPE_LABEL(unreachable)"
        append_failed_detail "$SCOPE_LABEL" "$db"
        outcome_scope_skipped "$SCOPE_LABEL" "bead store unreachable"
        continue
    fi
    database_selected "$db" || continue
    case "
$VISITED_DBS
" in
        *"
$db
"*) continue ;;
    esac
    VISITED_DBS="${VISITED_DBS}${db}
"
    TOTAL=$((TOTAL + 1))

    dest_rc=0
    dest_detail=$(ensure_backup_destination "$db") || dest_rc=$?
    if [ "$dest_rc" -eq 2 ]; then
        UNSUPPORTED=$((UNSUPPORTED + 1))
        echo "backup: $SCOPE_LABEL ($db): bd does not support backup for this scope's transport; skipped" >&2
        outcome_scope_skipped "$SCOPE_LABEL" "bd-backup-unsupported"
        continue
    elif [ "$dest_rc" -ne 0 ]; then
        append_failed_db "$db(backup init failed)"
        append_failed_detail "$db" "$dest_detail"
        outcome_scope_skipped "$SCOPE_LABEL" "backup destination failed"
        continue
    fi

    sync_failure_detail=""
    if sync_failure_detail=$(sync_scope); then
        SYNCED=$((SYNCED + 1))
        SYNCED_DBS="${SYNCED_DBS}${db} ${SCOPE_RIG}
"
        drop_old_backup "$db" || echo "backup: $SCOPE_LABEL ($db): cannot remove the old backup in $RENEW_DIR" >&2
    else
        append_failed_db "$db(sync failed)"
        append_failed_detail "$db" "$sync_failure_detail"
        outcome_scope_skipped "$SCOPE_LABEL" "backup sync failed"
    fi
done <<EOF
$SCOPE_SPECS
EOF

FAILED_COUNT=$FAILED
OFFSITE_STATUS="skipped"

# Offsite publication. Each of its two passes is bound by
# GC_BACKUP_OFFSITE_TIMEOUT (default 300s) so a wedged NFS/SSH mount cannot eat
# the whole order timeout.
OFFSITE_TIMEOUT="${GC_BACKUP_OFFSITE_TIMEOUT:-300}"
case "$OFFSITE_TIMEOUT" in
    ''|*[!0-9]*|0) OFFSITE_TIMEOUT=300 ;;
esac

# publish_offsite sends the pieces first, then the manifests that name them, and
# removes what is gone at the very end. A publication that is cut off, even the
# one after a renewal that replaces every piece, leaves the offsite copy whole.
publish_offsite() {
    run_bounded "$OFFSITE_TIMEOUT" rsync -a --exclude=/.renew --exclude=manifest \
        "$BACKUP_ARTIFACT_DIR/" "$OFFSITE_PATH/" 2>/dev/null &&
        run_bounded "$OFFSITE_TIMEOUT" rsync -a --delete --delete-after --exclude=/.renew \
            "$BACKUP_ARTIFACT_DIR/" "$OFFSITE_PATH/" 2>/dev/null
}

if [ -n "$OFFSITE_PATH" ]; then
    if [ ! -d "$BACKUP_ARTIFACT_DIR" ]; then
        OFFSITE_STATUS="missing-artifacts"
    elif same_path "$BACKUP_ARTIFACT_DIR" "$CITY_ABS/.beads/dolt"; then
        # rsync --delete from a live store's data dir would mirror (and on a
        # misconfigured offsite path, destroy) the wrong tree.
        OFFSITE_STATUS="invalid-source"
    elif backup_is_aside; then
        # rsync --delete would take the backup that is aside for one that is gone.
        OFFSITE_STATUS="unsettled-renewal"
    elif publish_offsite; then
        OFFSITE_STATUS="ok"
    else
        OFFSITE_STATUS="failed"
    fi
fi

if [ "$FAILED_COUNT" -gt 0 ]; then
    OLD_BACKUPS=$(report_old_backups)
    dolt_escalate \
        "Dolt backup: $FAILED_COUNT/$TOTAL databases failed to sync [MEDIUM]" \
        "Failed databases:$FAILED_DBS

Each backup sync was attempted up to $BACKUP_SYNC_ATTEMPTS times with a ${BACKUP_SYNC_TIMEOUT_SECS}s bound per attempt. Diagnostics (common credential shapes redacted; a failed sync reports its first failed attempt):$FAILED_DETAILS

A scope listed here has no backup newer than its last successful sync, so the recoverable copy is as old as that run. Check freshness per scope with gc bd backup status.

If the backup job has replaced a backup since this mail, $OLD_BACKUP_LOG says where the old one lies and until when it stays.${OLD_BACKUPS:+

$OLD_BACKUPS}" \
        "dolt-backup:required-sync" "$FAILED_DBS|$FAILED_DETAILS" \
        || true
else
    dolt_resolve_incident "dolt-backup:required-sync" || true
fi

case "$OFFSITE_STATUS" in
    ok) dolt_resolve_incident "dolt-backup:offsite" || true ;;
    skipped) ;;
    *)
        dolt_escalate \
            "Dolt backup: offsite publication $OFFSITE_STATUS [MEDIUM]" \
            "Local backup succeeded ($SYNCED/$TOTAL scopes) but publication to $OFFSITE_PATH did not.
Status: $OFFSITE_STATUS. Bound: ${OFFSITE_TIMEOUT}s (raise with GC_BACKUP_OFFSITE_TIMEOUT).
Raising it past the run's remaining budget also needs timeout raised in
examples/bd/dolt/orders/mol-dog-backup.toml, or the controller kills this run
mid-rsync and this escalation never fires.
Until this clears, the only copy of these databases is on this host." \
            "dolt-backup:offsite" "$OFFSITE_STATUS" \
            2>/dev/null || true
        ;;
esac

if [ "$SYNCED" -eq 0 ]; then
    outcome_write skipped "no bead scope was backed up"
elif [ "$OUTCOME_SCOPES_JSON" != "[]" ] || [ "$FAILED_COUNT" -gt 0 ]; then
    outcome_write partial "some bead scopes were not backed up"
fi

# Renewals come last: whatever becomes of one, this run's backups are made,
# published and reported.
RENEW_DEADLINE=$((SECONDS + RENEW_TIMEOUT_SECS))
RENEWED=0
NOT_RENEWED=""
while read -r db SCOPE_RIG; do
    [ -n "$db" ] || continue
    SCOPE_LABEL="city"
    [ -z "$SCOPE_RIG" ] || SCOPE_LABEL="rig:$SCOPE_RIG"
    renew_rc=0
    renew_detail=$(renew_backup "$db" </dev/null) || renew_rc=$?
    case "$renew_rc" in
        0)
            RENEWED=$((RENEWED + 1))
            echo "backup: $SCOPE_LABEL ($db): $renew_detail"
            ;;
        1) ;;
        *)
            NOT_RENEWED="${NOT_RENEWED:+$NOT_RENEWED, }$db"
            echo "backup: $SCOPE_LABEL ($db): not renewed: $renew_detail" >&2
            ;;
    esac
    settle_renewal "$db" || echo "backup: $db: cannot tidy up after a renewal in $RENEW_DIR" >&2
done <<EOF
$SYNCED_DBS
EOF
report_old_backups | sed 's/^/backup: /'
record_old_backups

SUMMARY="backup — synced: $SYNCED/$TOTAL, unsupported: $UNSUPPORTED, offsite: $OFFSITE_STATUS"
[ "$RENEWED" -eq 0 ] || SUMMARY="$SUMMARY, renewed: $RENEWED"
[ -z "$NOT_RENEWED" ] || SUMMARY="$SUMMARY, not renewed: $NOT_RENEWED"
dolt_notify_done "$SUMMARY"
echo "backup: $SUMMARY"
