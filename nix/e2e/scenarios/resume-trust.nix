# Reporting a file for the next cycle and writing it again now are both right; recording it is not.
#
# Slots 1-3: the plan. 4-5: the cycle that has to follow.
{ lib, pkgs }:

{
  description = "a resumed write never records what it did not check against the source";

  cartridges = [
    256
    256
    256
    256
    256
  ];
  memorySize = 2048;
  diskSize = 6144;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    def zero_fill(machine, path):
        """The shape a power cut leaves: right size, no content."""
        prog = "import os,sys\np=sys.argv[1]\nn=os.stat(p).st_size\nopen(p,'r+b').write(bytes(n))\n"
        machine.succeed(f"python3 -c {shlex.quote(prog)} {shlex.quote(path)}")

    with subtest("a tree with enough objects for a kill to land early"):
        make_source(machine, spec="tiny=200,small=120,medium=20", seed=71)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "56MB", "-max-group", "16MB",
        )
        volumes = plan_volumes(machine)
        assert len(volumes) >= 3, f"this scenario needs three volumes, plan has {volumes}"
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)
        write_volume(machine, 1, "-quiet")

    with subtest("a write is killed after a few objects"):
        mount = load(machine, 2)
        start_background(
            machine,
            f"kura write -workdir {WORKDIR} -mount {mount} -quiet -volume {volumes[1]}",
            "/tmp/write.pid",
            "/tmp/write.log",
        )
        kill_once_started(machine, "/tmp/write.pid", mount)
        placed = machine.succeed(f"find {mount}/data -type f | sort").split()
        assert len(placed) >= 2, f"the kill landed before two data objects were placed: {placed}"

    with subtest("between the kill and the resume, the medium and the source both change"):
        damaged = placed[0]
        zero_fill(machine, damaged)
        # data/<path> mirrors the source path
        edited_object = placed[1]
        edited_source = "/" + os.path.relpath(edited_object, f"{mount}/data")
        machine.succeed(f"test -f {shlex.quote(edited_source)}")
        rewrite_in_place(machine, edited_source)
        unload(machine)

    with subtest("the resume runs, and the rest of the plan is written"):
        mount = load(machine, 2)
        status, out = kura_status(machine, "write", "-workdir", WORKDIR, "-mount", mount, "-quiet")
        unload(machine)
        machine.log(f"resume: status {status}\n{out}")
        last = write_until_done(machine, 3)

    with subtest("the next cycle re-sources whatever the resume could not vouch for"):
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "56MB", "-max-group", "16MB",
        )
        last = write_until_done(machine, last + 1)

    with subtest("what comes back is the source as it is now"):
        for s in range(1, last + 1):
            restore_volume(machine, s, "/tmp/restored")
        assert_trees_identical(machine, STORAGE, restored_path("/tmp/restored"))
  '';
}
