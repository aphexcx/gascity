---
name: gc-mail
description: Sending and reading messages between agents
---

# Messaging (Mail)

Mail is bead-based messaging between agents. Messages are beads with
type=message, stored in the bead store.

## Sending

```
gc mail send <to> -m "message body"                    # Send a message
gc mail send <to> -s "Subject" -m "message body"       # Send with subject
gc mail reply <id> -m "reply body"                     # Reply to a message
gc mail reply <id> -s "Re: topic" -m "reply body"      # Reply with subject
```

A body of several lines goes in a here-document after `-m -`. gc reads
standard input only for `-m -`: a here-document given in place of a body is
refused with nothing sent, and so is a reply with no body.

```
gc mail reply <id> -m - <<'EOF'
First line of the reply.
Second line.
EOF
gc mail send <to> -s "Subject" -m - <<'EOF'
First line of the body.
Second line.
EOF
```

Add `--notify` to ask for the recipient's turn as well. Exit 4 then means the
mail is stored but no turn was requested: do not send it again, run the
`gc session nudge` command the last line names. Exit 1 is a failed command: a
mail is stored only if a `Sent message` line names it.

For repeating notifications (a patrol or cooldown order that re-detects the
same condition every run), add `--dedup <key>`: the send is suppressed (exit
0) while a previous message with the same key is still live in the same
mailbox, so the recipient gets at most one copy per stream instead of one per
interval. Once they archive it, the stream may alert again. Dedup needs a
provider that can query its own message history; the built-in one can, and a
provider that cannot sends normally and says so on stderr, so treat
suppression as best effort rather than a guarantee.

```
gc mail send worker -s "disk warning" -m "..." --dedup "disk-warn:hq"
```

## Reading

```
gc mail inbox                          # List unread messages
gc mail count                          # Count unread messages
gc mail peek <id>                      # Preview a message without marking read
gc mail read <id>                      # Read a message (marks as read)
gc mail thread <id>                    # Show full conversation thread
```

## Managing

```
gc mail archive <id>                   # IRRECOVERABLE: closes the underlying bead, despite the name
gc mail mark-read <id>                 # Mark as read without displaying
gc mail mark-unread <id>              # Mark as unread
gc mail delete <id>                    # IRRECOVERABLE: alias for archive; closes the underlying bead
gc mail check                          # Check for new mail (used in hooks)
```

`archive` and `delete` are the same operation under two names: both close the
message's underlying bead, which takes it out of every mail view for good.
Neither files it away for later reading, and there is no reversible "put this
away" path. Prefer `mark-read` when you want a message out of the unread count
while it stays readable.
