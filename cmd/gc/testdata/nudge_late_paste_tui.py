"""Claude-shaped terminal boundary for the late-paste integration proof.

A bracketed paste lands in the draft. A paste with a newline shows as one
"[Pasted text #N +L lines]" placeholder; a one-line paste shows inline, broken
into rows at the pane width the way Claude Code breaks them (whole words wrap,
a token longer than a row splits). A control file holds input back: while it
reads "hide" the composer shows nothing of the draft (the terminal took the
paste and the app has not shown it); while it reads "drop" input is discarded
(the app lost it). While it reads "turn N" a turn runs that takes no Enter,
"tasks N" is such a turn with a task under its spinner, "words N" one that shows
the busy words in place of a spinner, and while it reads "deaf N" an idle client
takes none; in all four the composer shows the draft from the Nth paste on.
"over" ends each. In these five the screen is drawn only when it or the window's
size changed: a capture never meets half a frame of a row that stands. Each
submitted prompt is logged as one JSON line.

argv: LOG CONTROL [BUSY_SECONDS [COLLAPSE]]
A paste of fewer than COLLAPSE newlines (1 when left out) shows inline.
"""
import json
import os
import sys
import termios
import textwrap
import threading
import time
import tty

TURNS = ("turn", "tasks", "words")
PASTE_START, PASTE_END = b"\x1b[200~", b"\x1b[201~"

log_path, control_path = sys.argv[1], sys.argv[2]
busy_seconds = float(sys.argv[3]) if len(sys.argv) > 3 else 1.0
collapse = int(sys.argv[4]) if len(sys.argv) > 4 else 1

lock = threading.Lock()
segments = []  # [text, placeholder or None]
pastes = 0
busy_until = 0.0


def mode():
    try:
        with open(control_path) as control:
            return control.read().strip()
    except FileNotFoundError:
        return ""


def log(record):
    with open(log_path, "a") as out:
        out.write(json.dumps(record) + "\n")


def shown(width):
    text = "".join(placeholder or value for value, placeholder in segments)
    rows = []
    for line in text.split("\n"):
        rows += textwrap.wrap(line, width=width, expand_tabs=False, replace_whitespace=False,
                              drop_whitespace=False, break_on_hyphens=False) or [""]
    return "\r\n  ".join(rows)


def render():
    last = None
    while True:
        with lock:
            word, _, first = mode().partition(" ")
            busy = word in TURNS or time.monotonic() < busy_until
            hidden = word == "hide" or pastes < int(first or 0)
            draft = "" if hidden else shown(os.get_terminal_size().columns - 4)
        frame = ["\x1b[2J\x1b[H", "fake-claude-tui\r\n", "\r\n"]
        spinner = "esc to interrupt" if word == "words" else "✻ Thinking… (1s · esc to interrupt)"
        frame.append(spinner + "\r\n" if busy else "\r\n")
        if word == "tasks":
            frame.append("  ⎿  ☐ Wait for build… (step 2 of 3)\r\n")
        frame.append("────────────────────\r\n❯ %s\r\n────────────────────\r\n" % draft)
        frame.append("  ? for shortcuts\r\n")
        drawn = ("".join(frame), os.get_terminal_size())
        if drawn != last or word not in TURNS + ("deaf", "over"):
            sys.stdout.write(drawn[0])
            sys.stdout.flush()
        last = drawn
        time.sleep(0.05)


def take(ch):
    global busy_until
    if ch == b"\x15":
        segments.clear()
    elif ch in (b"\r", b"\n") and mode().startswith(TURNS + ("deaf",)):
        log({"event": "lost-enter"})
    elif ch in (b"\r", b"\n"):
        text = "".join(value for value, _ in segments)
        if text.strip():
            log({"event": "submit", "text": text})
            segments.clear()
            busy_until = time.monotonic() + busy_seconds
        else:
            log({"event": "empty-enter"})
    elif ch >= b" ":
        segments.append([ch.decode("utf-8", "replace"), None])


fd = sys.stdin.fileno()
previous = termios.tcgetattr(fd)
tty.setraw(fd)
sys.stdout.write("\x1b[?2004h")
sys.stdout.flush()
threading.Thread(target=render, daemon=True).start()
escape = bytearray()
pasting = None
try:
    while True:
        ch = os.read(fd, 1)
        if not ch:
            break
        if mode() == "drop":
            continue
        if escape:
            escape.extend(ch)
            sequence = bytes(escape)
            if sequence == PASTE_START:
                pasting, escape = bytearray(), bytearray()
                continue
            if sequence == PASTE_END:
                text = pasting.decode("utf-8", "replace").replace("\r\n", "\n").replace("\r", "\n")
                with lock:
                    pastes += 1
                    placeholder = "[Pasted text #%d +%d lines]" % (pastes, text.count("\n")) if text.count("\n") >= collapse else None
                    segments.append([text, placeholder])
                pasting, escape = None, bytearray()
                continue
            if PASTE_START.startswith(sequence) or PASTE_END.startswith(sequence):
                continue
            # A bare Escape: the byte after it is input of its own.
            escape = bytearray()
        if ch == b"\x1b":
            escape = bytearray(ch)
            continue
        if pasting is not None:
            pasting.extend(ch)
            continue
        with lock:
            take(ch)
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, previous)
