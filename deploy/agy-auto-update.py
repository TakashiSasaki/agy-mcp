#!/usr/bin/env python3
"""Update the ordinary AGY and roll the verified executable to local MCP services."""
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

HOME_DIR = Path.home()
SOURCE = Path(os.environ.get("AGY_AUTO_SOURCE", HOME_DIR / ".local/bin/agy"))
ROOT = Path(os.environ.get("AGY_AUTO_ROOT", HOME_DIR / ".local/opt/agy/managed"))
MCP = Path(os.environ.get("AGY_AUTO_MCP", HOME_DIR / "go/bin/agy-mcp"))
STATE = Path(os.environ.get("AGY_MCP_STATE_DIR", HOME_DIR / ".local/state/agy-mcp"))
PROFILE = Path(os.environ.get("AGY_AUTO_PROFILE", HOME_DIR / ".gemini/antigravity-cli"))
SYSTEMCTL = os.environ.get("AGY_AUTO_SYSTEMCTL", "systemctl")
CURRENT = ROOT / "current"
RELEASES = ROOT / "releases"
ENV = dict(os.environ, AGY_CLI_DISABLE_AUTO_UPDATE="true", AGY_MCP_STATE_DIR=str(STATE))


def run(args, timeout=30, **kw):
    return subprocess.run([str(x) for x in args], check=True, timeout=timeout, env=ENV, **kw)


def version(path):
    text = run([path, "--version"], capture_output=True, text=True, timeout=15).stdout.strip()
    if not re.fullmatch(r"\d+\.\d+\.\d+", text):
        raise RuntimeError("AGY returned an invalid version")
    return text


def current_target():
    try:
        return CURRENT.resolve(strict=True)
    except FileNotFoundError:
        return None


def source_matches_current():
    target = current_target()
    if target is None or target.parent != RELEASES.resolve() or not re.fullmatch(r"[0-9a-f]{64}", target.name):
        return False
    with SOURCE.open("rb") as src:
        before = os.fstat(src.fileno())
        digest = hashlib.file_digest(src, "sha256").hexdigest()
        after = os.fstat(src.fileno())
    now = SOURCE.stat()
    identity = lambda s: (s.st_dev, s.st_ino, s.st_size, s.st_mtime_ns)
    return identity(before) == identity(after) == identity(now) and digest == target.name


def stage():
    RELEASES.mkdir(parents=True, exist_ok=True)
    temp = Path(tempfile.mkdtemp(prefix=".staging-", dir=RELEASES))
    try:
        dest = temp / "agy"
        h = hashlib.sha256()
        with SOURCE.open("rb") as src, dest.open("xb") as out:
            before = os.fstat(src.fileno())
            while block := src.read(1024 * 1024):
                h.update(block)
                out.write(block)
            after = os.fstat(src.fileno())
            now = SOURCE.stat()
        if (before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns) != (after.st_dev, after.st_ino, after.st_size, after.st_mtime_ns) or (now.st_dev, now.st_ino, now.st_size, now.st_mtime_ns) != (after.st_dev, after.st_ino, after.st_size, after.st_mtime_ns):
            raise RuntimeError("AGY changed while staging; retry on the next check")
        dest.chmod(0o555)
        found = version(dest)
        final = RELEASES / h.hexdigest()
        if final.exists():
            if not final.is_dir() or final.is_symlink() or version(final / "agy") != found:
                raise RuntimeError("existing AGY snapshot is invalid")
            with (final / "agy").open("rb") as existing:
                if hashlib.file_digest(existing, "sha256").hexdigest() != h.hexdigest():
                    raise RuntimeError("existing AGY snapshot has changed")
        else:
            temp.chmod(0o555)
            temp.rename(final)
            temp = None
        return final, found
    finally:
        if temp is not None:
            temp.chmod(0o700)
            shutil.rmtree(temp)


def set_current(target):
    temp = ROOT / (".current-" + str(os.getpid()))
    try:
        temp.symlink_to(target)
        os.replace(temp, CURRENT)
    finally:
        temp.unlink(missing_ok=True)


def unit_pid(unit):
    result = run([SYSTEMCTL, "--user", "show", unit, "-p", "MainPID", "--value"], capture_output=True, text=True)
    return int(result.stdout.strip())


def healthy(target):
    try:
        daemon_pid = unit_pid("antigravity-cli-daemon.service")
        worker_pid = unit_pid("agy-mcp-sync.service")
        worker = json.loads((PROFILE / ".agy-mcp-sync/worker.json").read_text())
        if not (daemon_pid > 0 and worker_pid > 0 and
                os.path.samefile(f"/proc/{daemon_pid}/exe", target / "agy") and
                worker.get("pid") == worker_pid and
                Path(worker.get("agy_path", "")) == target / "agy"):
            return False
        status = run([target / "agy", "remote-control", "status"], capture_output=True, text=True, timeout=10)
        return "Daemon status: active" in status.stdout.splitlines()
    except (OSError, ValueError, subprocess.SubprocessError, json.JSONDecodeError):
        return False


def restart_services(target):
    run([SYSTEMCTL, "--user", "restart", "antigravity-cli-daemon.service"], timeout=60)
    run([SYSTEMCTL, "--user", "restart", "agy-mcp-sync.service"], timeout=70)
    for _ in range(40):
        if healthy(target):
            return
        time.sleep(0.5)
    raise RuntimeError("daemon or sync worker did not load the target AGY")


def clean_releases(keep):
    for item in RELEASES.iterdir():
        if item in keep or item.is_symlink() or not item.is_dir() or not re.fullmatch(r"[0-9a-f]{64}", item.name):
            continue
        item.chmod(0o700)
        shutil.rmtree(item)


def switch(candidate):
    candidate = Path(candidate).resolve(strict=True)
    if candidate.parent != RELEASES.resolve(strict=True) or not re.fullmatch(r"[0-9a-f]{64}", candidate.name):
        raise RuntimeError("invalid staged AGY target")
    candidate_version = version(candidate / "agy")
    if tuple(map(int, candidate_version.split("."))) < (1, 5, 4):
        raise RuntimeError("AGY candidate is older than the cloud sync minimum")
    old = current_target()
    if old is not None and tuple(map(int, candidate_version.split("."))) < tuple(map(int, version(old / "agy").split("."))):
        raise RuntimeError("refusing to replace AGY with an older version")
    if old == candidate and healthy(candidate):
        return
    try:
        if old != candidate:
            set_current(candidate)
        restart_services(candidate)
    except Exception:
        if old is not None and old != candidate:
            set_current(old)
            try:
                restart_services(old)
            except Exception as rollback_error:
                print(f"rollback recovery failed: {rollback_error}", file=sys.stderr)
        raise
    clean_releases({candidate, old})
    print(f"AGY MCP now serving {version(candidate / 'agy')}", flush=True)


def update():
    STATE.mkdir(parents=True, exist_ok=True)
    ROOT.mkdir(parents=True, exist_ok=True)
    with (STATE / "auto-update.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("AGY update already running; retry on the next check")
            return
        run([SOURCE, "update"], timeout=300)
        if source_matches_current() and healthy(current_target()):
            print(f"AGY {version(SOURCE)} is current")
            return
        candidate, found = stage()
        if current_target() == candidate and healthy(candidate):
            print(f"AGY {found} is current")
            return
        # The existing watchdog guard holds the profile admission lock and
        # checks live jobs and interactive conversations before invoking us.
        env = dict(ENV, AGY_MCP_AGY_PATH=str(CURRENT / "agy"))
        subprocess.run([str(MCP), "sync-watchdog", "--", sys.executable, str(Path(__file__).resolve()), "switch", str(candidate)], check=True, timeout=180, env=env)
        if current_target() != candidate:
            print(f"AGY {found} staged; profile busy, retry on the next check")
        elif not healthy(candidate):
            raise RuntimeError("AGY rollout has not reached a healthy state")
        else:
            print(f"AGY MCP now serving {found}", flush=True)


def main():
    if sys.argv[1:] == []:
        update()
    elif len(sys.argv) == 3 and sys.argv[1] == "switch":
        switch(sys.argv[2])
    else:
        raise RuntimeError("usage: agy-auto-update.py [switch <staged-path>]")


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, subprocess.SubprocessError) as exc:
        print(f"AGY automatic update failed: {exc}", file=sys.stderr)
        sys.exit(1)
