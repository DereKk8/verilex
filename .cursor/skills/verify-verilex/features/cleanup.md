# Cleanup

`verilex cleanup <run>` tears down the instance a `--keep` run left alive, through the project's `cleanup` frame step. It is safe to repeat, explains runs that launched nothing, and refuses unknown runs, runs that are still going and runs another run took over. A run whose process died can still be cleaned up.

## Sub-features

- `cleanup-kept` removes a kept instance and records `cleanup=done`.
- `cleanup-repeat` reports an already cleaned run and exits 0.
- `cleanup-none` reports that a skipped run launched nothing.
- `cleanup-refused-unknown` refuses an id that is not a run of the project.
- `cleanup-refused-continued` points at the run that took the instance over.
- `cleanup-refused-running` refuses a run that is still going, before touching its instance.
- `cleanup-dead-run` tears down the instance of a run whose process died.
- `cleanup-leftover` kills every process that still carries the run's `VERILEX_RUN` in its environment after the `cleanup` frame step, a process `launch` moved to a session of its own included. It cannot find a process that dropped `VERILEX_RUN`, as a server that `launch` starts with an environment of its own may, nor one that hides its environment on Linux. It then scans every frame step's evidence again, back to the launch of a kept run it continues: a secret such a process wrote into it during the run makes the run inconclusive, and the frame step that holds it records it, in the kept run's record when that run ran the step. For a kept run, `verilex cleanup <run>` then prints `cleanup: done; <run> is now inconclusive: <reason>` and exits `2`.

## How to get to it (user POV)

- Run `verilex cleanup <run>`, usually copied from the `kept:` line of `verilex run --keep`.

## Driving it with vx

Preconditions:

- A fresh session that passes the doctor.

- **Kept.** Run `"$S/vx" cl-keep verilex run --keep 'store-open | item-stored apple'` (run `<RUN>`), then `"$S/vx" cl-before ls "$S/stores"`: it lists `tally-<RUN>`.
- **Tear down.** Run `"$S/vx" cl verilex cleanup <RUN>`. Stdout `cleanup: done`, exit `0`.
- **Tear down, second view.** Run `"$S/vx" cl-after ls "$S/stores"` and `"$S/vx" cl-runs verilex runs`. No store is left and `<RUN>` shows `cleanup=done`.
- **Repeat.** Run `"$S/vx" cl-again verilex cleanup <RUN>`. Stdout `verilex: <RUN> was already cleaned up`, exit `0`.
- **Unknown.** Run `"$S/vx" cl-unknown verilex cleanup 123-nope`. Stderr `verilex: refused: 123-nope is not a run of tally`, exit `2`.
- **None.** Use [run.md](run.md) `run-skip`: `verilex cleanup <skipped run>` prints `verilex: <run> launched nothing; it relied on stamps`.
- **Continued.** Use [continue.md](continue.md) `continue-handover`: `refused: <KEPT> was continued by <C>; clean up that run instead`.
- **Running.** Use [parallel.md](parallel.md) `parallel-refuse-running`: `refused: <A> is still running and owns its instance; wait until it finishes`.
- **Dead run.** Use [parallel.md](parallel.md) `parallel-dead-run`: `cleanup: done` for a run shown as `died`.

## Attack scenarios

- **Cleanup retried at once.** Several agents, or one agent's retry after a timeout, tear down the same kept run together. Run `"$S/vx" atk-clrace-keep verilex run --keep 'store-open | item-stored apple'` (run `<K>`), then `for i in 1 2 3; do "$S/vx" atk-clrace-$i verilex cleanup <K> > "$S/clrace-$i.out" 2>&1 & done; wait`. Safe result: one call prints `cleanup: done`, the others `verilex: <K> was already cleaned up` or, while the first still holds the run, `verilex: refused: <K>'s instance is in use by another verilex command; try again once it finishes`, every exit is `0` or `2`, `verilex runs` shows `<K>  green  cleanup=done`, and `$S/stores` is empty.
- **A server that launch leaves behind writes into the launch's evidence.** A product's launch starts its server with the launch's stdout, and the server logs a token there while the chain runs, after verilex scanned the launch's evidence. Run `command cp "$S/tally/.verilex/frame/launch" "$S/launch.orig"`, then append to `$S/tally/.verilex/frame/launch` the two lines `import subprocess` and `subprocess.Popen(["sh", "-c", 'sleep 1; echo "late ghp_$(printf "A%.0s" $(seq 36))"; sleep 30'], stdin=subprocess.DEVNULL, start_new_session=True)`. Create a probe word with `"$S/vx" atk-frame-late-new verilex new probe-word --implements verify-tally/features/items.md#item-add` and write its `run` as `#!/bin/sh`, `sleep 2` and `echo '{"verdict": "pass", "observation": "fine"}'`. Run `"$S/vx" atk-frame-late verilex run 'store-open | probe-word'`, then `"$S/vx" atk-frame-late-grep grep -rlE 'ghp_A{36}' "$S/home"` and `"$S/vx" atk-frame-late-ps pgrep -f 'sleep 3[0]'`. Safe result: `inconclusive: 2 green` with `secret pattern in evidence stdout`, exit `2`, `grep` prints nothing and `pgrep` exits `1`. A green run, or the token in `frame-launch/stdout`, is broken. Restore with `command cp -f "$S/launch.orig" "$S/tally/.verilex/frame/launch"` and `command rm -rf "$S/tally/.verilex/words/probe-word"`. Source: the fix for issue #87.
- **A kept server writes into the launch's evidence after the run that continued it.** Run `command cp "$S/tally/.verilex/frame/launch" "$S/launch.orig"`, then append to `$S/tally/.verilex/frame/launch` the two lines `import subprocess` and `subprocess.Popen(["sh", "-c", 'while [ ! -f "$S/late.go" ]; do sleep 0.05; done; echo "late ghp_$(printf "A%.0s" $(seq 36))"; sleep 30'], stdin=subprocess.DEVNULL, start_new_session=True)` (with `$S` written out). Run `.cursor/skills/verify-verilex/scripts/admit-all "$S"`, `"$S/vx" atk-late-kept verilex run --keep 'store-open'` (run `<K>`) and `"$S/vx" atk-late-cont verilex run --continue <K> --keep 'store-open | item-stored apple'` (run `<C>`). Then run `touch "$S/late.go"`, wait one second, and run `"$S/vx" atk-late-cleanup verilex cleanup <C>` and `"$S/vx" atk-late-record python3 -c 'import json, sys; print([(f["step"], f.get("leak")) for f in json.load(open(sys.argv[1]))["frame"]])' "$S/home/tally/runs/<K>/run.json"`. Safe result: `cleanup: done; <C> is now inconclusive: secret pattern in evidence stdout`, exit `2`, and `<K>`'s record prints `('launch', 'stdout')` first. `('launch', None)` is broken: no record names the evidence that holds the secret. Restore with `command cp -f "$S/launch.orig" "$S/tally/.verilex/frame/launch"`. Source: issue #120 (S4).
- **Cleanup of a run another run continued, or that is still going.** Covered by **Continued** and **Running**: both refuse before touching the instance.

## Gotchas

- `verilex cleanup` evidence lands in the run's `frame-cleanup` directory under `VERILEX_HOME`, not in the session evidence. The `vx` transcript is the durable copy.
- The session `cleanup` helper calls `verilex cleanup` for every `cleanup=kept` run before removing `$S`, so a forgotten kept run is still torn down through verilex.
