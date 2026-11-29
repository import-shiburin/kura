{ lib, pkgs }:

{
  description = "the wrong cartridge is refused, at one fixed mount point";

  cartridges = [
    128
    128
    128
  ];
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    FOREIGN = "/var/lib/kura/foreign"

    with subtest("a tree that needs more than one cartridge"):
        make_source(machine, spec="tiny=100,small=40,medium=4", seed=23)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "16MB", "-max-group", "8MB",
        )
        volumes = plan_volumes(machine)
        assert len(volumes) >= 2, f"expected a multi-volume plan, got {volumes}"

    with subtest("a blank cartridge becomes the volume the plan names"):
        blank(machine, 1)
        blank(machine, 2)
        write_volume(machine, 1)
        mount = load(machine, 1)
        header = read_json(machine, f"{mount}/kura.volume.json")
        assert header["volume"] == volumes[0], f"stamped as {header['volume']}, plan said {volumes[0]}"
        unload(machine)

    with subtest("writing with nothing mounted is refused"):
        # /mnt/lto is then a bare directory that every later check would accept (DESIGN §10.1)
        machine.fail("mountpoint -q /mnt/lto")
        out = kura(
            machine, "write", "-workdir", WORKDIR,
            "-mount", "/mnt/lto", fails=True,
        )
        assert_contains(out, "is not a mount point", "unmounted path")
        assert_contains(out, "on no medium", "unmounted path")
        left = machine.succeed("find /mnt/lto -type f | wc -l").strip()
        assert left == "0", f"a refused write left {left} files on the host's disk"

    with subtest("re-inserting a written cartridge when the plan wants the next one is refused"):
        out = write_volume(machine, 1, fails=True)
        assert_contains(out, f"the drive holds volume {volumes[0]}", "wrong cartridge")
        assert_contains(out, f"expects {volumes[1]}", "wrong cartridge")

    with subtest("the right cartridge is accepted"):
        write_volume(machine, 2)

    with subtest("identity follows the medium across a swap, at one mount point"):
        first = verify_volume(machine, 1)
        assert_contains(first, f"=== VERIFY {volumes[0]}", "slot 1 identity")
        second = verify_volume(machine, 2)
        assert_contains(second, f"=== VERIFY {volumes[1]}", "slot 2 identity")

    with subtest("asking for a volume the plan does not contain is refused"):
        out = write_volume(machine, 1, "-volume", "LTO099", fails=True)
        assert_contains(out, "no volume", "unknown volume")

    with subtest("a cartridge from a different archive is refused as foreign"):
        # a second archive over the same tree is what DESIGN §8.1 recommends over erasure coding
        blank(machine, 3)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", FOREIGN,
            "-capacity", "16MB", "-max-group", "8MB", "-prefix", "FOR",
        )
        write_volume(machine, 3, workdir=FOREIGN)

        # the archive header is checked before the volume header: foreign, not merely the wrong cartridge
        out = write_volume(machine, 3, fails=True)
        assert_contains(out, "belongs to archive", "foreign volume")

    with subtest("the rest of the plan is written"):
        for slot in range(3, len(volumes) + 1):
            blank(machine, slot)
            write_volume(machine, slot)

    with subtest("re-running a finished plan does nothing rather than writing again"):
        assert_contains(write_volume(machine, 1), "already been written", "exhausted plan")

    with subtest("re-writing one volume explicitly resumes instead of duplicating"):
        # an overwrite is an error, so a repeated write has to recognise what it already placed
        write_volume(machine, 1, "-volume", volumes[0])
        assert_contains(verify_volume(machine, 1), "Clean.", "verify after a repeated write")

    with subtest("-volume makes a read an assertion about which cartridge is in"):
        # verify and restore have no plan to check the medium against
        out = verify_volume(machine, 1, "-volume", volumes[1], "-no-mark", fails=True)
        assert_contains(out, f"the drive holds volume {volumes[0]}", "verify assertion")

        out = restore_volume(machine, 1, "/tmp/wrong-restore", "-volume", volumes[1], fails=True)
        assert_contains(out, f"the drive holds volume {volumes[0]} but -volume asked for {volumes[1]}", "restore assertion")
        assert count_files(machine, "/tmp/wrong-restore") == 0, "a refused restore still produced files"

    with subtest("an object no record accounts for is reported, not tidied away"):
        # deleting it would destroy the evidence of a write the catalog lost track of (DESIGN §8.1)
        mount = load(machine, 1)
        machine.succeed(f"mkdir -p {mount}/data/orphan && echo stray > {mount}/data/orphan/left-behind")
        out = kura(machine, "verify", "-workdir", WORKDIR, "-mount", mount, "-no-mark")
        assert_contains(out, "no record accounts for", "unclaimed objects")
        assert_contains(out, "data/orphan/left-behind", "the unclaimed object is named")
        machine.succeed(f"test -e {mount}/data/orphan/left-behind")
        machine.succeed(f"rm -r {mount}/data/orphan")
        unload(machine)

    with subtest("reading a blank cartridge says so rather than failing obscurely"):
        blank(machine, 2)
        assert_contains(verify_volume(machine, 2, "-no-mark", fails=True), "blank", "blank cartridge")
  '';
}
