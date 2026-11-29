{ lib, pkgs }:

{
  description = "a killed write and a power cut both resume to a verifiable volume";

  cartridges = [
    256
    256
    256
    128 # a fresh archive, for the first-write hazard below
  ];
  memorySize = 2048;
  diskSize = 6144;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("a tree with enough objects that a kill lands early in the run"):
        # an interruption lands two objects in, so the object count is what makes that mid-write
        make_source(machine, spec="tiny=200,small=120,medium=20", seed=61)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "56MB", "-max-group", "16MB",
        )
        volumes = plan_volumes(machine)
        assert len(volumes) >= 3, f"this scenario needs three volumes, plan has {volumes}"
        machine.log(f"plan: {volumes}")

    with subtest("the first volume establishes the archive"):
        # not one that gets interrupted: an interrupted first write is its own case, below
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)
        write_volume(machine, 1, "-quiet")
        assert_contains(kura(machine, "volumes", "-workdir", WORKDIR), volumes[0], "inventory")

    with subtest("a write killed mid-flight leaves objects but no catalog record"):
        mount = load(machine, 2)
        start_background(
            machine,
            f"kura write -workdir {WORKDIR} -mount {mount} -quiet -volume {volumes[1]}",
            "/tmp/write1.pid",
            "/tmp/write1.log",
        )
        kill_once_started(machine, "/tmp/write1.pid", mount)

        placed = count_files(machine, f"{mount}/data", f"{mount}/containers")
        assert placed >= 2, f"the kill landed before anything was written ({placed} objects)"
        unload(machine)

        # a run that finished would have recorded the volume
        inventory = kura(machine, "volumes", "-workdir", WORKDIR)
        assert volumes[1] not in inventory, (
            f"{volumes[1]} was recorded despite the kill; the write outran it:\n{inventory}"
        )

    with subtest("re-running the same write resumes over what is already there"):
        out = write_volume(machine, 2, "-quiet")
        assert "already exists" not in out, f"resume tried to rewrite an object:\n{out}"
        assert_contains(verify_volume(machine, 2), "Clean.", "verify after resume")

    with subtest("a power cut during the next volume is survivable"):
        mount = load(machine, 3)
        start_background(
            machine,
            f"kura write -workdir {WORKDIR} -mount {mount} -quiet -volume {volumes[2]}",
            "/tmp/write2.pid",
            "/tmp/write2.log",
        )
        crash_once_started(machine, "/tmp/write2.pid", mount)

        machine.start()
        machine.wait_for_unit("multi-user.target")

        inventory = kura(machine, "volumes", "-workdir", WORKDIR)
        assert volumes[2] not in inventory, (
            f"{volumes[2]} was recorded before the power cut; the write outran it:\n{inventory}"
        )

    with subtest("after the reboot the volume can be finished and verifies"):
        # how much survived is the medium's business; what is asserted is that the archive converges
        write_volume(machine, 3, "-quiet")
        assert_contains(verify_volume(machine, 3), "Clean.", "verify after the power cut")

    with subtest("what came back is what went in"):
        for slot in range(1, len(volumes) + 1):
            restore_volume(machine, slot, "/tmp/restored")
        assert_trees_identical(machine, STORAGE, restored_path("/tmp/restored"))

    with subtest("an interrupted FIRST write can be finished, not orphaned"):
        # regression: an interrupted first write lost the archive ID, and every later run refused the cartridge it had stamped
        FRESH = "/var/lib/kura/fresh"
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", FRESH,
            "-capacity", "56MB", "-max-group", "16MB", "-prefix", "NEW",
        )
        fresh = plan_volumes(machine, plan_path(FRESH))

        blank(machine, 4)
        mount = load(machine, 4)
        start_background(
            machine,
            f"kura write -workdir {FRESH} -mount {mount} -quiet -volume {fresh[0]}",
            "/tmp/write3.pid",
            "/tmp/write3.log",
        )
        kill_once_started(machine, "/tmp/write3.pid", mount)

        stamped = read_json(machine, f"{mount}/kura.archive.json")
        assert stamped["archive"], "the medium was not stamped before objects were written"

        header = catalog_header(machine, catalog_path(FRESH))
        assert header.get("archive") == stamped["archive"], (
            f"catalog names {header.get('archive')!r}, the medium names {stamped['archive']!r}"
        )

        kura(machine, "write", "-workdir", FRESH,
             "-mount", mount, "-volume", fresh[0], "-quiet")
        unload(machine)

        assert_contains(verify_volume(machine, 4, workdir=FRESH), "Clean.", "verify of the finished volume")

    with subtest("a catalog that lost its archive ID adopts the medium's"):
        # the medium is the authority (DESIGN §11); only the ID comes back, not the records
        machine.succeed(f"rm {catalog_path(FRESH)}")
        out = write_volume(machine, 4, "-volume", fresh[0], "-quiet", workdir=FRESH)
        assert_contains(out, "adopting archive " + stamped["archive"], "adoption from the medium")
  '';
}
