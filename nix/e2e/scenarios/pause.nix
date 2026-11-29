# DESIGN §11.1. Slots 1-4: one archive, for the pause, a withdrawn request and a stale one. 5-7: a
# second archive, whose pause is on its cycle's first volume, outlives a write of another volume, and
# meets a second signal.
{ lib, pkgs }:

{
  description = "a pause stops a write cleanly, survives a poweroff, and is told apart from a crash";

  cartridges = [
    128
    128
    128
    128
    128
    128
    128
  ];
  memorySize = 2048;
  diskSize = 6144;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    RESUME = os.path.join(WORKDIR, "resume.jsonl.gz")
    REQUEST = os.path.join(WORKDIR, "PAUSE")
    SECOND = "/var/lib/kura/second"
    SECOND_RESUME = os.path.join(SECOND, "resume.jsonl.gz")

    def start_write(tag, mount, *extra, workdir=WORKDIR):
        """Start a write in the background, recording the writer's pid and, once it exits, its status."""
        pid, rc = f"/tmp/{tag}.pid", f"/tmp/{tag}.rc"
        args = " ".join(shlex.quote(str(a)) for a in extra)
        inner = (
            f"kura write -workdir {shlex.quote(str(workdir))} -mount {shlex.quote(mount)} -quiet {args}"
            f" & p=$!; echo $p >{pid}; wait $p; echo $? >{rc}"  # a shell running two commands execs neither
        )
        start_background(machine, f"sh -c {shlex.quote(inner)}", f"/tmp/{tag}.shell.pid", f"/tmp/{tag}.log")
        return pid, rc

    def thaw(pid_file, dwell=2):
        """Let the writer go after `dwell` frozen seconds: it stats the flag at most once a second, and finishes the volume before it looks again."""
        machine.succeed(f"sleep {dwell}", f'kill -CONT "$(cat {shlex.quote(pid_file)})"')

    def exit_status(rc_file):
        wait_for(machine, f"test -s {shlex.quote(rc_file)}")  # -s: the redirection creates it before the digits are in
        return int(machine.succeed(f"cat {shlex.quote(rc_file)}").strip())

    def entry_count(index, workdir=WORKDIR):
        p = read_json(machine, plan_path(workdir))
        return len((p["volumes"] or [])[index]["entries"])

    with subtest("a plan whose second volume has a long tail to leave behind"):
        # the second volume carries the small-file tail, so a pause two objects in leaves most of it to go
        make_source(machine, spec="tiny=200,small=120,medium=20", seed=67)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
        )
        volumes = plan_volumes(machine)
        assert len(volumes) >= 4, f"this scenario needs four volumes, plan has {volumes}"
        assert entry_count(1) >= 5, (
            f"{volumes[1]} holds {entry_count(1)} entries; a pause needs a volume with a tail left after it"
        )
        machine.log(f"plan: {volumes}")
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)

    with subtest("the first volume establishes the archive"):
        # a paused first volume is the second archive's case
        write_volume(machine, 1, "-quiet")
        assert_contains(kura(machine, "volumes", "-workdir", WORKDIR), volumes[0], "inventory")

    with subtest("kura pause stops the write at an object boundary and exits non-zero"):
        mount = load(machine, 2)
        pid, rc = start_write("paused", mount, "-volume", volumes[1])
        freeze_once_started(machine, pid, mount)

        placed = count_files(machine, f"{mount}/data", f"{mount}/containers")
        assert placed >= 2, f"the freeze landed before anything was written ({placed} objects)"

        out = kura(machine, "pause", "-workdir", WORKDIR)
        assert_contains(out, "to stop at the next object boundary", "what kura pause says")
        machine.succeed(f"test -s {REQUEST}")
        thaw(pid)

        assert exit_status(rc) != 0, (
            "a pause exited 0, which tells a wrapper script to move on and leave this cartridge half written"
        )

        report = machine.succeed("cat /tmp/paused.log")
        assert_contains(report, f"=== PAUSED {volumes[1]} ===", "the pause report")
        assert_contains(report, "kura pause: pausing after", "the acknowledgement")
        assert_contains(report, "is flushed and safe to eject, and the host can be switched off.", "the pause report")
        assert_contains(report, f"Resume with: kura write -mount {mount} -workdir {WORKDIR} -volume {volumes[1]}", "the pause report")

        machine.fail(f"test -e {REQUEST}")  # consumed by the run that honoured it

        checkpoint = catalog_header(machine, RESUME)
        assert checkpoint["volume"] == volumes[1], (
            f"the checkpoint names {checkpoint['volume']}, the paused volume was {volumes[1]}"
        )
        assert checkpoint["generation"] == 1, f"the checkpoint names generation {checkpoint['generation']}"
        assert checkpoint.get("objects", 0) >= 1, (
            "the checkpoint vouches for nothing, so there was nothing to pause"
        )
        assert checkpoint.get("remaining", 0) > 0, (
            "nothing was left to write, so the run finished the volume and this proves nothing"
        )
        unload(machine)

    with subtest("the pause committed nothing, to the catalog or to the medium"):
        inventory = kura(machine, "volumes", "-workdir", WORKDIR)
        assert volumes[1] not in inventory, (
            f"{volumes[1]} was recorded despite the pause:\n{inventory}"
        )

        mount = load(machine, 2)
        indexes = count_files(machine, f"{mount}/generations")
        assert indexes == 0, f"a paused volume carries {indexes} catalog copies; it must carry none"
        objects = count_files(machine, f"{mount}/data", f"{mount}/containers")
        assert objects >= 2, f"only {objects} objects on the medium; the pause recorded more than it placed"
        unload(machine)

    with subtest("a paused volume leaves the cycle part written, so plan refuses to replace it"):
        # volume 1, written, would refuse it alone; what this pins is the paused volume named as still to go
        before = read_json(machine, plan_path())["id"]
        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
            fails=True,
        )
        assert_contains(out, "is only part written", "the refusal")
        assert_contains(out, volumes[1], "the refusal")
        after = read_json(machine, plan_path())["id"]
        assert before == after, (
            f"the refused plan replaced the plan anyway ({before} -> {after}), stranding the paused cartridge"
        )

    with subtest("the host is switched off and brought back"):
        machine.shutdown()
        machine.start()
        machine.wait_for_unit("multi-user.target")

        checkpoint = catalog_header(machine, RESUME)
        assert checkpoint["volume"] == volumes[1], "the checkpoint did not survive the poweroff"

        out = kura(machine, "pause", "-clear", "-workdir", WORKDIR)
        assert_contains(out, "nothing to withdraw", "kura pause -clear with no request outstanding")
        assert_contains(out, f"{volumes[1]} is paused at generation 1", "what is paused")

    with subtest("the resume adopts what the pause vouched for, without reading it back"):
        out = write_volume(machine, 2, "-quiet")
        assert_contains(out, "came from a pause and were taken as written, without being read back", "the resume")
        assert "were already present from an interrupted run" not in out, (
            f"the resume read objects back despite the pause vouching for them:\n{out}"
        )
        machine.fail(f"test -e {RESUME}")  # spent: a later run must not be offered its records again
        assert_contains(kura(machine, "volumes", "-workdir", WORKDIR), volumes[1], "inventory after the resume")
        assert_contains(verify_volume(machine, 2), "Clean.", "verify of the resumed volume")

    with subtest("a request withdrawn before the write notices it is not honoured"):
        # frozen between the request and the withdrawal, so the write looks and finds nothing, with no race
        mount = load(machine, 3)
        pid, rc = start_write("withdrawn", mount, "-volume", volumes[2])
        freeze_once_started(machine, pid, mount)
        kura(machine, "pause", "-workdir", WORKDIR)
        out = kura(machine, "pause", "-clear", "-workdir", WORKDIR)
        assert_contains(out, "withdrawn", "kura pause -clear")
        machine.fail(f"test -e {REQUEST}")
        thaw(pid)

        status = exit_status(rc)
        assert status == 0, f"a withdrawn request still stopped the write (exit {status})"
        report = machine.succeed("cat /tmp/withdrawn.log")
        assert "=== PAUSED" not in report, f"the write paused after the request was withdrawn:\n{report}"
        assert_contains(report, "=== WROTE", "the write report")
        machine.fail(f"test -e {RESUME}")
        unload(machine)
        assert_contains(kura(machine, "volumes", "-workdir", WORKDIR), volumes[2], "inventory")

    with subtest("a request left over from an earlier run is cleared, not obeyed"):
        kura(machine, "pause", "-workdir", WORKDIR)
        out = write_volume(machine, 4, "-quiet")
        assert_contains(out, "clearing a pause request left over from an earlier run", "the stale request")
        assert "=== PAUSED" not in out, f"a stale request stopped a fresh write:\n{out}"
        assert_contains(out, "=== WROTE", "the write report")
        machine.fail(f"test -e {REQUEST}")

    with subtest("what came back is what went in"):
        for slot in range(1, len(volumes) + 1):
            restore_volume(machine, slot, "/tmp/restored")
        assert_trees_identical(machine, STORAGE, restored_path("/tmp/restored"))

    with subtest("a pause on the first volume of a cycle is still a part-written cycle"):
        # nothing is recorded for this generation, so only the checkpoint says the cycle started
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", SECOND,
            "-capacity", "48MB", "-max-group", "16MB", "-prefix", "NEW",
        )
        second = plan_volumes(machine, plan_path(SECOND))
        assert len(second) >= 2, f"this subtest needs two volumes, plan has {second}"
        blank(machine, 5)
        blank(machine, 6)

        mount = load(machine, 5)
        pid, rc = start_write("second", mount, "-volume", second[0], workdir=SECOND)
        freeze_once_started(machine, pid, mount)
        kura(machine, "pause", "-workdir", SECOND)
        thaw(pid)
        assert exit_status(rc) != 0, f"the pause on {second[0]} exited 0"
        assert_contains(machine.succeed("cat /tmp/second.log"), f"=== PAUSED {second[0]} ===", "the pause report")
        unload(machine)

        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", SECOND,
            "-capacity", "48MB", "-max-group", "16MB", "-prefix", "NEW",
            fails=True,
        )
        assert_contains(out, "is only part written", "the refusal for a paused first volume")
        assert_contains(out, second[0], "the refusal")

    with subtest("a pause that names another volume is reported and left alone"):
        out = write_volume(machine, 6, "-quiet", "-volume", second[1], workdir=SECOND)
        assert_contains(out, f"is volume {second[0]} of generation 1, not {second[1]}", "the note about the pause")
        assert_contains(out, "leaving it alone", "the note about the pause")
        machine.succeed(f"test -s {SECOND_RESUME}")

    with subtest("and it still resumes afterwards"):
        out = write_volume(machine, 5, "-quiet", workdir=SECOND)
        assert_contains(out, "came from a pause and were taken as written, without being read back", "the resume")
        machine.fail(f"test -e {SECOND_RESUME}")
        assert_contains(verify_volume(machine, 5, workdir=SECOND), "Clean.", "verify of the resumed volume")

    with subtest("a second signal gives up waiting and accepts being a crash"):
        # TERM then HUP: a second instance of one signal merges with the first while the writer is stopped.
        # No dwell, as no flag is stat'd; the plan's last volume holds the big files, so the writer comes
        # back with megabytes to place and the handler's exit stays ahead of the ordinary pause.
        assert len(second) >= 4, f"this subtest needs the plan's fourth volume, plan has {second}"
        blank(machine, 7)
        mount = load(machine, 7)
        pid, rc = start_write("stopnow", mount, "-volume", second[3], workdir=SECOND)
        freeze_once_started(machine, pid, mount)
        quoted = shlex.quote(pid)
        machine.succeed(f'kill -TERM "$(cat {quoted})"', f'kill -HUP "$(cat {quoted})"')
        thaw(pid, dwell=0)

        assert exit_status(rc) != 0, "a write stopped by a second signal exited 0"
        report = machine.succeed("cat /tmp/stopnow.log")
        assert_contains(report, "stopping now", "what the second signal says")
        machine.fail(f"test -e {SECOND_RESUME}")
        unload(machine)

    with subtest("and that volume resumes the expensive way, by reading the medium"):
        out = write_volume(machine, 7, "-quiet", "-volume", second[3], workdir=SECOND)
        assert_contains(out, "were already present from an interrupted run", "the crash resume")
        assert "came from a pause" not in out, (
            f"a run stopped by a second signal left something behind to be trusted:\n{out}"
        )
        assert_contains(verify_volume(machine, 7, workdir=SECOND), "Clean.", "verify after the crash resume")
  '';
}
