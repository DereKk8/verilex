# gdb Python driver, Linux x86_64 only. Run verilex under gdb with it:
#   SWAP_SESSION="$S" gdb -q -batch -x swap-at-chmod.py --args verilex run ...
# It stops verilex at each fchmodat system call. At the first one, after the probe word wrote its
# run directory to $S/tally/chmod.ready, that names `run.json` or `run.lock` or an open file
# (`/proc/self/fd/N`), it moves the run's `run.json` (or `SWAP_NAME`) aside and puts a link to
# $S/chmod-outside in its place, then lets the call run. It logs every stop to $S/swap-at-chmod.log.
import gdb
import os

S = os.environ["SWAP_SESSION"]
NAME = os.environ.get("SWAP_NAME", "run.json")
ready = os.path.join(S, "tally", "chmod.ready")
outside = os.path.join(S, "chmod-outside")
log = open(os.path.join(S, "swap-at-chmod.log"), "a")


def mode():
    return "%o" % (os.stat(outside).st_mode & 0o7777)


for command in ("set pagination off", "set confirm off", "set debuginfod enabled off",
                "handle SIGURG SIGPIPE SIGCHLD nostop noprint pass", "catch syscall fchmodat", "run"):
    gdb.execute(command)
swapped = False
entry = True
while gdb.selected_inferior().pid != 0:
    frame = gdb.selected_frame()
    try:
        raw = gdb.selected_inferior().read_memory(int(frame.read_register("rsi")), 256).tobytes()
        path = raw.split(b"\0")[0].decode(errors="replace")
    except gdb.error:
        path = "?"
    log.write("%s path=%r outside=%s\n" % ("entry" if entry else "return", path, mode()))
    if entry and not swapped and os.path.exists(ready) and (path in ("run.json", "run.lock") or path.startswith("/proc/self/fd/")):
        run = open(ready).read().strip()
        os.rename(os.path.join(run, NAME), os.path.join(run, NAME + ".orig"))
        os.symlink(outside, os.path.join(run, NAME))
        swapped = True
        log.write("swapped %s/%s for a link to %s\n" % (run, NAME, outside))
    log.flush()
    entry = not entry
    try:
        gdb.execute("continue")
    except gdb.error:
        break
log.write("end swapped=%s outside=%s\n" % (swapped, mode()))
log.close()
