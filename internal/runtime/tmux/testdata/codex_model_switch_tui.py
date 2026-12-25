#!/usr/bin/env python3
"""Codex-shaped TUI that starts on the "Approaching rate limits" dialog.

It behaves as measured on Codex CLI 0.170.0. The dialog hides the composer,
swallows a paste, moves its highlight with Down (from the last row back to the
first), takes the highlighted row on Enter and closes on Escape. Behind it is a
composer that submits its text on Enter. What happened stays on the screen:
MODEL_KEPT, MODEL_SWITCHED or REMINDERS_OFF for the row taken, LOST for a
swallowed paste, SUBMITTED for a message.
"""
import os
import re
import sys
import termios
import tty

ROWS = ["Switch to gpt-6-luna", "Keep current model", "Keep current model (never show again)"]
KEYS = re.compile(r"\x1b\[200~(.*?)\x1b\[201~|(\x1b[\[O]B)|(\x1b)|([\r\n])|([^\x1b\r\n]+)", re.S)

dialog, row, draft, busy, events = True, 0, "", False, []


def draw():
    out = ["fake-codex-tui"] + events + [""]
    if dialog:
        out += ["  Approaching rate limits", "  Switch to gpt-6-luna for lower credit usage?", "", ""]
        out += ["%s %d. %s" % ("›" if i == row else " ", i + 1, label) for i, label in enumerate(ROWS)]
        out += ["", "  enter select · esc back"]
    else:
        if busy:
            out += ["• Working (1s • esc to interrupt)", ""]
        out += ["› " + draft, "", "  gpt-6 default · /tmp/demo"]
    sys.stdout.write("\x1b[2J\x1b[H" + "\r\n".join(out))
    sys.stdout.flush()


def key(match):
    global dialog, row, draft, busy
    paste, down, escape, enter, typed = match.groups()
    if dialog:
        if paste is not None:
            events.append("LOST " + paste)
        elif down:
            row = (row + 1) % len(ROWS)
        elif enter:
            dialog = False
            events.append(("MODEL_SWITCHED", "MODEL_KEPT", "REMINDERS_OFF")[row])
        elif escape:
            dialog = False
    elif enter and draft:
        events.append("SUBMITTED " + draft)
        draft, busy = "", True
    else:
        draft += paste or typed or ""


fd = sys.stdin.fileno()
old = termios.tcgetattr(fd)
try:
    tty.setraw(fd)
    sys.stdout.write("\x1b[?2004h")
    draw()
    while True:
        data = os.read(fd, 65536)
        if not data:
            break
        for m in KEYS.finditer(data.decode("utf-8", "ignore")):
            key(m)
        draw()
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, old)
