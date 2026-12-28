#!/usr/bin/env bash
# human_gate_reminder.sh — what the two orders that mail about human gates share.
#
# A gate has at most one live mail in its addressee's mailbox, whichever of the
# two orders sent it: both send under gate_reminder_key, and gc mail send
# --dedup holds a second mail back until the first is archived. That holds for
# one mailbox, so renudge-stale-human-gates archives the mail in the mailbox of
# an earlier addressee.
#
# renudge-stale-human-gates retires that mail once the gate is closed. To know
# which gates were mailed about, each order leaves a file named after the gate,
# holding the gate's rig (empty for HQ), before it sends. It is one file per
# gate because the two orders can run at the same time, and neither may write
# over what the other recorded.
#
# The sourcing script sets PACK_STATE_DIR.

GATE_REMINDER_DIR="$PACK_STATE_DIR/human-gate-reminders"

# gate_reminder_key <gate-id> prints the dedup key of the gate's mail.
gate_reminder_key() {
    printf 'gate:%s' "$1"
}

# gate_reminder_record <gate-id> <rig> notes that a mail about the gate may
# stand in a mailbox. It is written before the send: a run cut off in between
# leaves a note with no mail, which retires nothing, not a mail with no note.
gate_reminder_record() {
    mkdir -p "$GATE_REMINDER_DIR"
    printf '%s\n' "$2" >"$GATE_REMINDER_DIR/$1"
}
