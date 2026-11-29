{ lib, pkgs }:

{
  description = "a plan that over-promises the medium fails loudly and records nothing";

  cartridges = [ 64 ]; # too small for the plan below
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("a tree larger than the cartridge"):
        files, total = make_source(machine, spec="tiny=150,small=100,medium=6", seed=53)
        machine.log(f"source: {files} files, {total} bytes")

    with subtest("the plan holds back room for the volume's own index"):
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "160MB", "-max-group", "32MB",
        )
        p = read_json(machine, plan_path())
        assert len(p["volumes"]) == 1, f"expected a single-volume plan, got {len(p['volumes'])}"
        vol = p["volumes"][0]
        # reserved counts the default 1% headroom too, 1.6 MB here
        assert vol["reserved"] > 1_600_000, f"nothing reserved for metadata beyond the headroom: {vol}"
        assert vol["used"] <= vol["capacity"], f"plan overfills its own volume: {vol}"

    with subtest("writing it to a cartridge that cannot hold it fails against the device"):
        blank(machine, 1)
        out = write_volume(machine, 1, "-quiet", fails=True)
        assert_contains(out, "no space left on device", "the device's own refusal")

    with subtest("nothing is recorded for a volume that did not finish"):
        out = kura(machine, "volumes", "-workdir", WORKDIR)
        assert_contains(out, "no volumes recorded yet", "inventory after a failed write")

    with subtest("the device running out stops the write rather than skipping file after file"):
        # objects only, so ENOSPC lands on an object rather than a container;
        # regression: it came back as one more unwritable file, and the write went on
        objects = "/var/lib/kura/objects"
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", objects,
            "-capacity", "160MB", "-max-group", "32MB", "-tar-below", "0",
        )
        blank(machine, 1)
        out = write_volume(machine, 1, "-quiet", workdir=objects, fails=True)
        assert_contains(out, "volume full", "the full device named as a full volume")
        assert "could not be written" not in out, f"the full device was reported file by file:\n{out}"

    with subtest("a plan with no room on its volumes is refused rather than handed to write"):
        # regression: headroom that left no usable space planned no volumes, and write called the cycle done
        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-max-group", "16MB", "-headroom", "48MB",
            fails=True,
        )
        assert_contains(out, "leave nothing of a", "the plan with no room")
        assert len(plan_volumes(machine)) == 1, "the refused plan replaced the current one"

    with subtest("a split threshold that rounds to nothing is refused"):
        # 0.4 parses to zero bytes, and a zero-byte hole taken for a usable one cut zero-byte fragments forever
        out = kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "48MB", "-allow-split", "-split-min", "0.4",
            fails=True,
        )
        assert_contains(out, "-split-min must be at least 1 byte", "the refusal")
  '';
}
