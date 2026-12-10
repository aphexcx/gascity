#!/usr/bin/env python3
"""A stand-in for Claude Code's prompt hook phase, for gc's nudge tests.

It draws a Claude-Code-shaped pane and shows, on demand, the status a gc seat
shows while a prompt's two UserPromptSubmit hooks run. It logs each paste and
each Enter with the phase the pane showed when it arrived. No model, no hooks.

usage: nudge_faketui_hookphase.py LOG CONTROL

CONTROL is a file the test writes, read every frame:
  idle | busy | hook       show that phase
  hook-after-paste:N       busy, and show the hook phase for N seconds once
                           the next paste lands in an empty line
Any change to CONTROL ends a hook phase opened by a paste.
"""
import os
import sys
import termios
import threading
import time
import tty

logpath, ctlpath = sys.argv[1], sys.argv[2]
state = {"draft": "", "hook_until": 0.0, "armed": 0.0, "ctl": None}
lock = threading.Lock()

HOOK = "· Forming… (running UserPromptSubmit hooks… 1/2 · 3s)"
BUSY = "✶ Stewing… (12s · ↓ 40 tokens)"


def log(event, detail=""):
    with open(logpath, "a") as f:
        f.write("%.4f\t%s\t%s\n" % (time.monotonic(), event, detail))


def read_control():
    try:
        with open(ctlpath) as f:
            ctl = f.read().strip()
    except OSError:
        ctl = "idle"
    if ctl != state["ctl"]:
        state["ctl"], state["hook_until"], state["armed"] = ctl, 0.0, 0.0
        if ctl.startswith("hook-after-paste:"):
            state["armed"] = float(ctl.split(":", 1)[1])
    return ctl


def phase():
    ctl = read_control()
    if time.monotonic() < state["hook_until"]:
        return "hook"
    if ctl.startswith("hook-after-paste:"):
        return "busy"
    return ctl if ctl in ("idle", "busy", "hook") else "idle"


def render():
    while True:
        with lock:
            now = phase()
            draft = state["draft"]
        rows = ["\x1b[2J\x1b[H", "fake-claude-hookphase\r\n", "\r\n"]
        rows.append({"hook": HOOK, "busy": BUSY}.get(now, "") + "\r\n")
        rule = "─" * 40
        rows.append("%s\r\n❯ %s\r\n%s\r\n" % (rule, draft, rule))
        rows.append("  ⏵⏵ auto mode on%s\r\n" % (" · esc to interrupt" if now != "idle" else ""))
        sys.stdout.write("".join(rows))
        sys.stdout.flush()
        time.sleep(0.05)


threading.Thread(target=render, daemon=True).start()
log("START")

fd = sys.stdin.fileno()
old = termios.tcgetattr(fd)
try:
    tty.setraw(fd)
    while True:
        ch = os.read(fd, 1)
        if not ch:
            break
        b = ch[0]
        with lock:
            now = phase()
            if b in (0x0d, 0x0a):
                log("ENTER", now)
                if state["draft"].strip():
                    log("SUBMIT", state["draft"])
                    state["draft"] = ""
            elif b == 0x15:
                state["draft"] = ""
            elif b == 0x09 or 0x20 <= b < 0x7f or b >= 0x80:
                if state["draft"] == "":
                    log("PASTE", now)
                    if state["armed"]:
                        state["hook_until"] = time.monotonic() + state["armed"]
                        state["armed"] = 0.0
                state["draft"] += chr(b) if b < 0x80 else ch.decode("utf-8", "ignore")
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, old)
