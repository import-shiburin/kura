{ lib, pkgs }:

{
  description = "a flipped byte is caught, attributed to one file, and re-sourced";

  cartridges = [
    192
    192
    192
  ];
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("a written and verified archive"):
        make_source(machine, spec="tiny=200,small=60,medium=3", seed=31)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "64MB", "-max-group", "16MB",
        )
        volumes = plan_volumes(machine)
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)
            write_volume(machine, slot)
        for slot, vid in enumerate(volumes, start=1):
            assert_contains(verify_volume(machine, slot), "Clean.", f"first verify of {vid}")

    with subtest("one byte inside one container member is flipped"):
        mount = load(machine, 1)
        container = machine.succeed(
            f"find {mount}/containers -name '*.tar' -printf '%s %p\\n' | sort -rn | head -1 | cut -d' ' -f2-"
        ).strip()
        assert container, "no container to damage"
        # quoted: a grouped range is named like "[s01 .. s03].part001.tar"
        member = machine.succeed(f"mktree corrupt-member {shlex.quote(container)}").strip()
        damaged = "/" + member
        machine.log(f"damaged {damaged} inside {container}")
        unload(machine)

    with subtest("verify catches it and names the one file it cost"):
        out = verify_volume(machine, 1, fails=True)
        assert_contains(out, "FAILED to read back as recorded", "verify verdict")
        assert_contains(out, damaged, "the damaged file")
        assert_contains(out, "Marked lost in the catalog", "catalog update")

    with subtest("the blast radius is one file, not the container"):
        failures = [ln for ln in out.splitlines() if ln.strip().startswith("/srv/storage/")]
        assert len(failures) == 1, f"expected one damaged file, got {len(failures)}:\n" + "\n".join(failures)

    with subtest("the inventory reports the loss against the volume that holds it"):
        inventory = kura(machine, "volumes", "-workdir", WORKDIR)
        row = [ln.split() for ln in inventory.splitlines() if ln.split()[:1] == [volumes[0]]]
        assert row and row[0][-1] == "1", f"the LOST column does not count one file against {volumes[0]}:\n{inventory}"
        machine.log(inventory)

    with subtest("a restore of the damaged volume refuses to look complete"):
        out = restore_volume(machine, 1, "/tmp/partial", fails=True)
        assert_contains(out, "CANNOT be produced", "the refusal")
        assert_contains(out, damaged, "the lost file")

    with subtest("the next plan re-sources the lost file from the live tree"):
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "64MB", "-max-group", "16MB",
        )
        plan_text = machine.succeed(f"cat {plan_path()}")
        assert damaged in plan_text, f"generation 2 does not re-source {damaged}"

    with subtest("writing that generation restores the file to the archive"):
        gen2 = plan_volumes(machine)
        slot = len(volumes) + 1
        for vid in gen2:
            blank(machine, slot)
            write_volume(machine, slot)
            assert_contains(verify_volume(machine, slot), "Clean.", f"verify of {vid}")
            slot += 1

    with subtest("the marker comes off when a later read finds the bytes intact"):
        # the byte flipped back stands in for a clean read by another drive (DESIGN §5.1);
        # regression: nothing ever took a marker off
        mount = load(machine, 1)
        machine.succeed(f"mktree corrupt-member {shlex.quote(container)}")
        out = kura(machine, "verify", "-workdir", WORKDIR, "-mount", mount)
        unload(machine)
        assert_contains(out, "Clean.", "the re-read")
        assert_contains(out, "no longer marked", "the cleared marker")
        assert_contains(out, damaged, "the file it cleared")
        kura(machine, "at-gen", "-workdir", WORKDIR, "1")

    with subtest("a damaged copy of the volume's own index fails the scrub and costs no file"):
        # cut short, as a crash before the end-of-volume Sync leaves it
        mount = load(machine, 1)
        machine.succeed(f"truncate -s 100 {mount}/generations/g0001/catalog.001.jsonl.gz")
        out = kura(machine, "verify", "-workdir", WORKDIR, "-mount", mount, fails=True)
        unload(machine)
        assert_contains(out, "of the volume's own bookkeeping did not read back", "the report")
        assert_contains(out, "catalog.001.jsonl.gz", "the damaged copy")
        assert_contains(out, "nothing was marked lost", "the verdict")
        kura(machine, "at-gen", "-workdir", WORKDIR, "1")
  '';
}
