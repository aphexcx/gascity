#!/usr/bin/env python3
import json
import os
import subprocess
import sys


def main() -> int:
    try:
        payload = json.load(sys.stdin)
    except Exception:
        payload = {}

    session_id = str(payload.get("session_id") or "").strip()
    cwd = str(payload.get("cwd") or os.getcwd()).strip() or os.getcwd()

    env = os.environ.copy()
    home = env.get("HOME", "")
    # The added folders stand behind the session's PATH.
    path = env.get("PATH")
    added = f"{home}/go/bin:{home}/.local/bin:/opt/homebrew/bin:/usr/local/bin"
    env["PATH"] = f"{path}:{added}" if path else added
    env["GC_MANAGED_SESSION_HOOK"] = "1"
    env["GC_HOOK_EVENT_NAME"] = "SessionStart"
    env["GC_PROVIDER_SESSION_ID_REQUIRED"] = "kimi"
    if session_id:
        env["GC_PROVIDER_SESSION_ID"] = session_id

    # GC_BIN names the gc that runs this session. The session can outlive that
    # file, so a GC_BIN that cannot be run is dropped.
    if not os.access(env.get("GC_BIN", ""), os.X_OK):
        env.pop("GC_BIN", None)
    proc = subprocess.run([env.get("GC_BIN") or "gc", "prime", "--hook"], cwd=cwd, env=env)
    return proc.returncode


if __name__ == "__main__":
    raise SystemExit(main())
