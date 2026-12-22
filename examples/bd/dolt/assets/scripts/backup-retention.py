"""Read-only estimate for a quiescent Dolt file backup. Only Dolt can prune."""
from pathlib import Path
import hashlib
import os
import re
import stat
import sys
import time

ADDRESS = re.compile("[0-9a-v]{32}")
TABLE = re.compile(r"([0-9a-v]{32})(?:\.darc)?")


def plan(directory):
    if directory.resolve() != directory or not directory.is_dir():
        return None
    manifest = directory / "manifest"
    if manifest.is_symlink() or not manifest.is_file():
        return None
    original = hashlib.sha256(manifest.read_bytes()).digest()
    fields = manifest.read_text("ascii").strip().split(":")
    if (fields[:2] != ["5", "__DOLT__"] or len(fields) < 7 or len(fields) % 2 != 1
            or not all(ADDRESS.fullmatch(v) for v in fields[2:5])
            or not all(ADDRESS.fullmatch(v) for v in fields[5::2])
            or not all(v.isdigit() for v in fields[6::2])):
        return None
    keep = set(fields[5::2])
    found = set()
    candidates = {}
    cutoff = time.time() - 3600
    for path in directory.iterdir():
        info = path.lstat()
        if stat.S_ISDIR(info.st_mode):
            if path.name != "oldgen":
                return None
            # Native prune visits oldgen too. Check its activity without
            # inferring a keep set from the other generation's manifest.
            for entry in path.iterdir():
                old = entry.lstat()
                if not stat.S_ISREG(old.st_mode) or old.st_mtime >= cutoff:
                    return None
            continue
        if not stat.S_ISREG(info.st_mode) or info.st_mtime >= cutoff:
            return None
        table = TABLE.fullmatch(path.name)
        if table and table[1] != "v" * 32:
            if table[1] in keep:
                found.add(table[1])
            else:
                candidates[path] = info.st_size
    if keep != found or hashlib.sha256(manifest.read_bytes()).digest() != original:
        return None
    return candidates


if __name__ == "__main__":
    try:
        result = plan(Path(sys.argv[1]))
        if result:
            if os.getenv("GC_RETENTION_APPLY") == "1":
                receipts = Path(os.getenv("GC_RETENTION_RECEIPTS", ""))
                if (not receipts.is_absolute() or receipts.is_symlink() or not receipts.is_dir()
                        or not receipts.stat().st_mode & (stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH)
                        or not os.access(receipts, os.W_OK | os.X_OK)):
                    sys.exit("dolt retention stopped: unsafe or unavailable receipt directory")
            print(sum(result.values()))
    except (OSError, ValueError):
        sys.exit("dolt retention stopped: unavailable manifest")
