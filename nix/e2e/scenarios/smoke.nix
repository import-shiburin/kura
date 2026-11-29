{ lib, pkgs }:

{
  description = "the harness is sound: cartridges, binary, coverage collection";

  cartridges = [
    256
    256
  ];
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("cartridges are addressable by slot, not by kernel device order"):
        machine.succeed("test -e /dev/disk/by-id/virtio-kura-slot-1")
        machine.succeed("test -e /dev/disk/by-id/virtio-kura-slot-2")
        machine.log(machine.succeed("lsblk -o NAME,SIZE,SERIAL"))

    with subtest("a cartridge can be formatted, loaded, and ejected"):
        blank(machine, 1)
        mount = load(machine, 1)
        assert mount == "/mnt/lto", f"mounted at {mount}"
        machine.succeed("mountpoint -q /mnt/lto")
        unload(machine)
        machine.fail("mountpoint -q /mnt/lto")

    with subtest("the fixture generator is deterministic across trees"):
        make_source(machine, spec="tiny=8,small=4", seed=7, root="/tmp/a")
        make_source(machine, spec="tiny=8,small=4", seed=7, root="/tmp/b")
        machine.succeed("diff -r /tmp/a /tmp/b")

    with subtest("kura runs and reports its version"):
        assert_contains(kura(machine, "version"), "kura ", "version output")

    # os.Exit paths, which no in-process test survives
    with subtest("an unknown subcommand is refused with usage"):
        out = kura(machine, "definitely-not-a-command", fails=True)
        assert_contains(out, "unknown command", "unknown-command error")
        assert_contains(out, "Usage:", "usage text")

    with subtest("help is not an error"):
        assert_contains(kura(machine, "help"), "Commands:", "help output")

    with subtest("required flags are enforced rather than defaulted"):
        # the error itself, since every usage dump says "(required)" too
        assert_contains(kura(machine, "write", fails=True), "error: -mount is required", "write with no flags")
        assert_contains(kura(machine, "verify", fails=True), "error: -mount is required", "verify with no flags")
        assert_contains(kura(machine, "restore", fails=True), "error: -mount and -into are both required",
                        "restore with no flags")

    with subtest("restoring from an archive that holds nothing says so"):
        empty = "/var/lib/kura/planned-only"
        machine.succeed(f"mkdir -p {empty} && echo '{{}}' > {empty}/plan.json")
        out = kura(
            machine, "restore", "-workdir", empty,
            "-mount", "/tmp/no-such-mount", "-into", "/tmp/nowhere", fails=True,
        )
        assert_contains(out, "no generation has been written", "empty catalog")

    with subtest("a workdir that was never created is a different error"):
        # regression: a mistyped path loaded as an empty catalog and reported an empty archive
        out = kura(
            machine, "restore", "-workdir", "/var/lib/kura/nothing-here",
            "-mount", "/tmp/no-such-mount", "-into", "/tmp/nowhere", fails=True,
        )
        assert_contains(out, "no workdir", "absent workdir")

    with subtest("per-command help lists that command's flags"):
        # every command has -workdir, and the top-level usage does not
        for cmd in ["plan", "write", "pause", "verify", "restore", "volumes", "history", "at-gen"]:
            assert_contains(kura(machine, cmd, "-h"), "-workdir string", f"`kura {cmd} -h`")

    with subtest("running with no arguments at all prints usage and fails"):
        assert_contains(kura(machine, fails=True), "Usage:", "bare invocation")

    with subtest("plan's optional outputs and modes"):
        make_source(machine, spec="tiny=20,small=6", seed=3)
        machine.succeed(f"touch {STORAGE}/notes.skipme")
        machine.succeed("printf '%s\\n' '*.skipme' > /tmp/ex.txt")

        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-lists", "/tmp/lists",
            "-exclude-from", "/tmp/ex.txt",
            "-capacity", "16MB",
        )
        assert_contains(out, "per-volume file lists written to", "-lists")

        volumes = plan_volumes(machine)
        for vid in volumes:
            machine.succeed(f"test -s /tmp/lists/{vid}.files")
        assert count_files(machine, "/tmp/lists") == len(volumes)
        machine.succeed(f"! grep -q skipme /tmp/lists/{volumes[0]}.files")

    with subtest("bad values for plan's flags are refused before anything is scanned"):
        for flag, value, needle in [
            ("-headroom", "-5%", "error: -headroom"),
            ("-headroom", "100%", "error: -headroom"),
            ("-tar-below", "bogus", "for flag -tar-below"),
            ("-capacity", "99999999999999999999", "for flag -capacity"),
        ]:
            out = kura(machine, "plan", "-root", STORAGE, "-workdir", WORKDIR,
                       "-dry-run", flag, value, fails=True)
            assert_contains(out, needle, f"{flag} {value} is named")
            assert "scanning" not in out, f"{flag} {value} was refused only after the scan:\n{out}"

    with subtest("plan with no -root is refused"):
        out = kura(machine, "plan", "-workdir", WORKDIR, "-dry-run", fails=True)
        assert_contains(out, "at least one -root is required", "missing -root")

    with subtest("a stray argument is refused rather than ignored"):
        # regression: parsing stops at a non-flag, so every flag after a stray argument was dropped
        for args in (
            ["plan", "-root", STORAGE, "extra", "-dry-run"],
            ["write", "-mount", "/mnt/lto", "extra", "-quiet"],
            ["pause", "extra"],
            ["verify", "-mount", "/mnt/lto", "extra"],
            ["restore", "-mount", "/mnt/lto", "-into", "/tmp/nowhere", "extra"],
            ["volumes", "extra"],
            ["history", "extra"],
        ):
            assert_contains(kura(machine, *args, fails=True), 'error: unexpected argument "extra"', f"kura {args[0]}")

    with subtest("at-gen wants exactly one generation"):
        for args in ([], ["1", "2"]):
            out = kura(machine, "at-gen", "-workdir", WORKDIR, *args, fails=True)
            assert_contains(out, "kura at-gen [flags] GENERATION", f"at-gen {args!r}")

    with subtest("volumes names a volume never verified as owed a scrub"):
        blank(machine, 1)
        write_volume(machine, 1, "-quiet")
        out = kura(machine, "volumes", "-workdir", WORKDIR)
        assert_contains(out, "Most overdue first", "an unverified volume")

    with subtest("a generation the catalog does not hold is refused"):
        # regression: at-gen 99 printed generation 1's tree and exited 0; restore -at-gen -5 called the catalog empty
        out = kura(machine, "at-gen", "-workdir", WORKDIR, "99", fails=True)
        assert_contains(out, "has not been written", "at-gen 99")
        for gen, needle in (("99", "has not been written"), ("-5", "1 or greater")):
            out = kura(
                machine, "restore", "-workdir", WORKDIR,
                "-mount", "/tmp/no-such-mount", "-into", "/tmp/nowhere", "-at-gen", gen,
                fails=True,
            )
            assert_contains(out, needle, f"restore -at-gen {gen}")

    with subtest("every invocation left coverage counters behind"):
        count = int(machine.succeed("ls -1 /var/lib/kura-coverage | wc -l").strip())
        assert count > 1, f"expected counter files in the coverage dir, found {count}"
  '';
}
