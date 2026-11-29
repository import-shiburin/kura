# Prepended to every scenario. The driver runs each command under set -euo pipefail, so a find over a
# directory not created yet, or a head that closes its pipe early, fails the whole command.

import json
import os
import re
import shlex
from datetime import timedelta

STORAGE = "/srv/storage"
WORKDIR = "/var/lib/kura/main"  # named: a scenario names it before any archive ID exists (workdir.nix covers the default)
COVERAGE_DIR = "/var/lib/kura-coverage"


def kura_status(machine, *args):
    return machine.execute("kura " + " ".join(shlex.quote(str(a)) for a in args) + " 2>&1")


def kura(machine, *args, fails=False):
    """Run kura, assert that it failed or succeeded as asked, and return its combined output."""
    status, out = kura_status(machine, *args)
    assert (status != 0) == fails, f"`kura {' '.join(str(a) for a in args)}` exited {status}:\n{out}"
    return out


def mktree(machine, *args):
    return machine.succeed("mktree " + " ".join(shlex.quote(str(a)) for a in args))


def make_source(machine, spec="tiny=120,small=60,medium=6,large=1", seed=1, root=STORAGE):
    """Create the tree to be archived, and return (file count, total bytes)."""
    out = mktree(machine, "gen", root, "--seed", seed, "--spec", spec)
    fields = dict(kv.split("=") for kv in out.split())
    return int(fields["files"]), int(fields["bytes"])


def blank(machine, slot):
    machine.succeed(f"cartridge blank {slot}")


def load(machine, slot):
    return machine.succeed(f"cartridge load {slot}").strip()


def unload(machine):
    machine.succeed("cartridge unload")


def restored_path(into, source=STORAGE):
    """Where a restore lands: the catalog's absolute paths, rebased under -into."""
    return os.path.join(into, source.lstrip("/"))


def count_files(machine, *dirs):
    """How many files are under these directories, a missing one counting as empty."""
    paths = " ".join(shlex.quote(d) for d in dirs)
    return int(machine.succeed(f"find {paths} -type f 2>/dev/null | wc -l || true").strip())


def wait_for(machine, cmd, seconds=120):
    """wait_until_succeeds with a timedelta, which the driver wants rather than a number."""
    machine.wait_until_succeeds(cmd, timeout=timedelta(seconds=seconds))


def freeze_once_started(machine, pidfile, mount):
    """SIGSTOP a running write once it has placed two objects; fails if the write ends first."""
    machine.log(machine.succeed(f"freeze {shlex.quote(pidfile)} {shlex.quote(mount)}").strip())


def kill_once_started(machine, pidfile, mount):
    freeze_once_started(machine, pidfile, mount)
    machine.succeed(f'pid=$(cat {shlex.quote(pidfile)}); kill -KILL "$pid"; while kill -0 "$pid" 2>/dev/null; do sleep 0.01; done')


def crash_once_started(machine, pidfile, mount):
    """Cut the power mid-write: sysrq b reboots without syncing, and the driver runs QEMU with -no-reboot."""
    freeze_once_started(machine, pidfile, mount)
    machine.execute("echo b > /proc/sysrq-trigger", check_return=False, check_output=False)
    machine.wait_for_shutdown()


def start_background(machine, cmd, pidfile, logfile):
    """Start a command in the guest and record its pid, which for kura is the binary's: the wrapper execs it."""
    machine.succeed(f"({cmd} >{logfile} 2>&1 & echo $! >{pidfile})")


def read_json(machine, path):
    return json.loads(machine.succeed(f"cat {shlex.quote(path)}"))


def catalog_header(machine, path):
    """The first line of a gzipped catalog or checkpoint."""
    prog = "import gzip,sys; print(gzip.open(sys.argv[1]).readline().decode())"
    return json.loads(machine.succeed(f"python3 -c {shlex.quote(prog)} {shlex.quote(path)}"))


def catalog_path(workdir=WORKDIR):
    return os.path.join(workdir, "catalog.jsonl.gz")


def plan_path(workdir=WORKDIR):
    return os.path.join(workdir, "plan.json")


def plan_volumes(machine, path=None):
    """The volume IDs a plan lays out, in order; a plan with nothing to write has null for them."""
    p = read_json(machine, path or plan_path())
    return [v["id"] for v in p.get("volumes") or []]


def manifest(machine, root):
    return json.loads(machine.succeed(f"mktree manifest {shlex.quote(root)}"))


def assert_trees_identical(machine, source, restored):
    machine.succeed(f"diff -r --no-dereference {shlex.quote(source)} {shlex.quote(restored)}")
    want, got = manifest(machine, source), manifest(machine, restored)
    differ = [(w, g) for w, g in zip(want, got) if w != g]
    assert not differ, f"{len(differ)} restored files differ in mode or mtime, first: {differ[0]}"


def assert_contains(haystack, needle, what="output"):
    assert needle in haystack, f"{what} did not contain {needle!r}:\n{haystack}"


def rewrite_in_place(machine, path, keep_mtime=False):
    """Same size, every byte changed, and the mtime moved on 2 s unless kept."""
    shift = 0 if keep_mtime else 2 * 10**9
    prog = (
        "import os,sys\n"
        "p=sys.argv[1]; st=os.stat(p)\n"
        "b=open(p,'rb').read()\n"
        "t=bytes(x ^ 0x5A for x in range(256))\n"
        "open(p,'wb').write(b.translate(t))\n"
        f"os.utime(p, ns=(st.st_atime_ns, st.st_mtime_ns + {shift}))\n"
    )
    machine.succeed(f"python3 -c {shlex.quote(prog)} {shlex.quote(path)}")


def state_file_count(report):
    """The file count out of an `at-gen` summary."""
    m = re.search(r"^\s+(\d+) files,", report, re.M)
    assert m is not None, f"no file count in the at-gen summary:\n{report}"
    return int(m.group(1))


def history_rows(report):
    """The HISTORY table as {generation: (written, volumes)}, written being "-" for an undated generation."""
    rows = {}
    for m in re.finditer(r"^[ \t]+(\d+)[ \t]+(\S+)[ \t]+\d+[ \t]+.+?[ \t]\+\d+[ \t]+-\d+[ \t]+\d+[ \t]*(.*)$", report, re.M):
        rows[int(m.group(1))] = (m.group(2), m.group(3).split())
    return rows


def delta_counts(report):
    """The DELTA vs CATALOG table from a plan report, as numbers."""
    counts = {}
    for label in ("unchanged", "new", "modified", "already written", "deleted"):
        m = re.search(rf"^\s+{re.escape(label)}\s+(\d+)\s", report, re.M)
        assert m is not None, f"no {label!r} count in the plan report:\n{report}"
        counts[label] = int(m.group(1))
    return counts


def write_volume(machine, slot, *extra, workdir=WORKDIR, fails=False):
    mount = load(machine, slot)
    out = kura(machine, "write", "-workdir", workdir, "-mount", mount, *extra, fails=fails)
    unload(machine)
    return out


def verify_volume(machine, slot, *extra, workdir=WORKDIR, fails=False):
    mount = load(machine, slot)
    out = kura(machine, "verify", "-workdir", workdir, "-mount", mount, *extra, fails=fails)
    unload(machine)
    return out


def restore_volume(machine, slot, into, *extra, workdir=WORKDIR, fails=False):
    mount = load(machine, slot)
    machine.succeed(f"mkdir -p {shlex.quote(into)}")
    out = kura(machine, "restore", "-workdir", workdir, "-mount", mount, "-into", into, *extra, fails=fails)
    unload(machine)
    return out


def write_until_done(machine, slot):
    """Write blank cartridges from `slot` on until the plan is spent, and return the last slot written."""
    while True:
        blank(machine, slot)
        if "already been written" in write_volume(machine, slot, "-quiet"):
            return slot - 1
        slot += 1


def collect_coverage(machine):
    """Copy the counters out of the VM; never fatal, so a scenario reports what it proved instead."""
    if not machine.booted:
        machine.start()
        machine.wait_for_unit("multi-user.target")

    status, out = machine.execute(f"ls -1 {COVERAGE_DIR} | wc -l")
    count = out.strip() if status == 0 else "?"
    machine.log(f"coverage: {count} counter files in {COVERAGE_DIR}")

    try:
        machine.copy_from_vm(COVERAGE_DIR, "")
    except Exception as e:
        machine.log(f"coverage: could not collect ({e})")
