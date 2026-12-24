"""second.py: which Dolt has the store's LOCK file open? One server holds the store; others come to the same folder. Every
/proc/PID/fd is read every few ms for as long as the others run. """
import fcntl
import glob
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time

base = tempfile.mkdtemp(prefix="second-", dir="/tmp")
data = base + "/data"
env = {"HOME": base, "PATH": os.environ["PATH"], "DOLT_ROOT_PATH": base, "DOLT_DISABLE_EVENT_FLUSH": "1"}


def dolt(*words, cwd=data, **kw):
    return subprocess.run(["dolt", *words], cwd=cwd, env=env, capture_output=True, text=True, timeout=60, **kw)


def server(port, log):
    return subprocess.Popen(["dolt", "sql-server", "--host", "127.0.0.1", "--port", str(port), "--data-dir", data], cwd=data,
                            env=env, stdout=open(log, "w"), stderr=subprocess.STDOUT)


def openers(want):
    found = {}
    for link in glob.glob("/proc/[0-9]*/fd/*"):
        try:
            s = os.stat(link)
        except OSError:
            continue
        if (s.st_dev, s.st_ino) in want:
            found.setdefault(int(link.split("/")[2]), set()).add(want[(s.st_dev, s.st_ino)])
    return found


def held(lock):
    with open(lock) as f:
        try:
            fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return False
        except BlockingIOError:
            return True


def ask(port, sql):
    return subprocess.run(["dolt", "--host", "127.0.0.1", "--port", str(port), "--user", "root", "--password", "", "--no-tls", "sql", "-q", sql],
                          cwd=base, env=env, capture_output=True, text=True, timeout=60)


os.makedirs(data + "/hq")
print("kernel", os.uname().release, "| /proc/locks", "there" if os.path.exists("/proc/locks") else "ABSENT", "|", dolt("version").stdout.split("\n")[0])
dolt("config", "--global", "--add", "user.name", "t")
dolt("config", "--global", "--add", "user.email", "t@example.com")
print("init", dolt("init", cwd=data + "/hq").returncode)
first = server(15501, base + "/first.log")
for _ in range(150):
    if ask(15501, "SELECT 1").returncode == 0:
        break
    time.sleep(0.2)
locks = glob.glob(data + "/**/.dolt/noms/LOCK", recursive=True)
want = {(os.stat(p).st_dev, os.stat(p).st_ino): p[len(data) + 1:] for p in locks}
print("locks", {p[len(data) + 1:]: held(p) for p in locks}, "| first server", first.pid, "| openers", openers(want))


def watch(name, proc, seconds):
    start, looks, seen, last = time.time(), 0, 0, 0.0
    while time.time() - start < seconds and proc.poll() is None:
        looks += 1
        if proc.pid in openers(want):
            seen += 1
            last = time.time() - start
    print("%s: pid %d, %d looks in %.1f s, had a LOCK open in %d of them, last at %.3f s; ended: %s; first has it still: %s; held: %s"
          % (name, proc.pid, looks, time.time() - start, seen, last, proc.poll(), first.pid in openers(want), all(held(p) for p in locks)))


second = server(15502, base + "/second.log")
watch("second server", second, 12)
print("  its answer:", (ask(15502, "SELECT COUNT(*) FROM dolt_log").stderr or "answers").strip()[:200] if second.poll() is None else "gone")
print("  its log:", open(base + "/second.log").read().strip().replace("\n", " / ")[-400:])
if second.poll() is None:
    second.terminate()
    second.wait(20)
client = subprocess.Popen(["dolt", "sql", "-q", "SELECT SLEEP(3)"], cwd=data + "/hq", env=env, stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
watch("dolt sql in the folder", client, 8)
os.kill(first.pid, signal.SIGSTOP)
time.sleep(0.5)
print("first frozen: openers", openers(want), "held", all(held(p) for p in locks))
third = server(15503, base + "/third.log")
watch("a server while the first is frozen", third, 8)
print("  its log:", open(base + "/third.log").read().strip().replace("\n", " / ")[-300:])
for p in (third, client):
    if p.poll() is None:
        p.kill()
os.kill(first.pid, signal.SIGKILL)
first.wait()
print("first killed: held", any(held(p) for p in locks), "openers", openers(want))
sys.stdout.flush()
shutil.rmtree(base, ignore_errors=True)
