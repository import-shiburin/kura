# Deletions are every live path the walk did not find, so a walk that finds nothing has to be a failure.
{ lib, pkgs }:

{
  description = "a root the scan cannot read is refused, not treated as empty";

  cartridges = [
    192
    192
    192
  ];
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("generation 1 is written"):
        files, _ = make_source(machine, spec="tiny=60,small=30,medium=3", seed=91)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
        )
        gen1 = plan_volumes(machine)
        for slot, vid in enumerate(gen1, start=1):
            blank(machine, slot)
            write_volume(machine, slot)
        n1 = state_file_count(kura(machine, "at-gen", "-workdir", WORKDIR, "1"))
        assert n1 == files

    with subtest("a root that does not exist is refused, not scanned as empty"):
        out = kura(
            machine, "plan",
            "-root", f"{STORAGE}-typo", "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
            fails=True,
        )
        assert_contains(out, "no such file or directory", "the missing root")
        assert read_json(machine, plan_path())["generation"] == 1, "the failed plan replaced the current one"

    with subtest("a root the scan finds empty is refused, not recorded as deleted"):
        # a source that failed to mount leaves an empty directory that walks cleanly
        machine.succeed("mkdir -p /srv/unmounted")
        out = kura(
            machine, "plan",
            "-root", f"/srv/unmounted={STORAGE}", "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
            fails=True,
        )
        assert_contains(out, "-allow-empty-root", "the way past is named")
        assert read_json(machine, plan_path())["generation"] == 1, "the refused plan replaced the current one"

    with subtest("a root reached through a symlink is walked"):
        machine.succeed(f"ln -s {STORAGE} /srv/link")
        out = kura(
            machine, "plan",
            "-root", f"/srv/link={STORAGE}", "-workdir", WORKDIR, "-dry-run",
            "-capacity", "48MB", "-max-group", "16MB",
        )
        counts = delta_counts(out)
        assert counts["deleted"] == 0, (
            f"a root that is a symlink reported the tree behind it as deleted: {counts}"
        )
        assert counts["unchanged"] == files, (
            f"a root that is a symlink found {counts['unchanged']} of {files} files: {counts}"
        )

    with subtest("a child mount is remembered by the plan that found files on it"):
        machine.succeed(f"mkdir -p {STORAGE}/child && mount -t tmpfs -o size=4m tmpfs {STORAGE}/child")
        machine.succeed(f"for i in 1 2 3; do head -c 1000 /dev/urandom > {STORAGE}/child/f$i; done")
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB",
        )
        planned = read_json(machine, plan_path())["id"]
        remembered = read_json(machine, f"{WORKDIR}/source-mounts.json")
        assert remembered == [f"{STORAGE}/child"], f"the plan remembered {remembered}"

    with subtest("a child mount that fails under a root with other files is refused"):
        # the rest of the root is intact, so the empty-root refusal has nothing to see
        machine.succeed(f"umount {STORAGE}/child && touch {STORAGE}/child/written-meanwhile")
        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB", fails=True,
        )
        assert_contains(out, f"{STORAGE}/child was a mount point at the last plan", "the missing mount")
        assert read_json(machine, plan_path())["id"] == planned, "the refused plan replaced the current one"

    with subtest("-allow-empty-root plans past a mount that really is gone"):
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB", "-allow-empty-root",
        )
        remembered = read_json(machine, f"{WORKDIR}/source-mounts.json")
        assert remembered == [], f"a mount the operator said is gone is still remembered: {remembered}"

    with subtest("nothing was tombstoned by any of that"):
        # nothing was written, so the plan left in the workdir is what the next write would tombstone
        deleted = read_json(machine, plan_path()).get("deleted")
        assert not deleted, f"the plan left in the workdir records deletions: {deleted}"
  '';
}
