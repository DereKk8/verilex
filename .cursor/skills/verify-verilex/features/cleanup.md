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
- `cleanup-leftover` kills every process the run started that still runs after the `cleanup` frame step, a process `launch` moved to a session of its own included, and scans every frame step's evidence again: a secret such a process wrote into it during the run makes the run inconclusive. For a kept run, `verilex cleanup <run>` then prints `cleanup: done; <run> is now inconclusive: <reason>` and exits `2`.
- `cleanup-records-passes` records a kept run's green steps in the ledger only when cleanup leaves the run not inconclusive. Before cleanup, and after a cleanup that turns the run inconclusive, `verilex plan` does not skip on that run. Each pass is dated when the run proved it, not at cleanup, and goes to the ledger the run used, whatever `VERILEX_LEDGER` cleanup runs with. A run whose record names no ledger, kept by a verilex from before runs recorded their ledger, records them in cleanup's own ledger.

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
- **Records passes.** Right after `admit-all`, run `"$S/vx" cl-pass-keep verilex run --keep store-open` (run `<K>`), then `"$S/vx" cl-pass-before verilex plan store-open`: `plan: skip 0, run 1; store-open: word admission changed`, because the kept run recorded no pass yet. Run `"$S/vx" cl-pass verilex cleanup <K>` (`cleanup: done`), then `"$S/vx" cl-pass-after verilex plan store-open`: `plan: skip 1, run 0` and `skip  store-open  relies on run <K>`.

## Attack scenarios

- **Cleanup retried at once.** Several agents, or one agent's retry after a timeout, tear down the same kept run together. Run `"$S/vx" atk-clrace-keep verilex run --keep 'store-open | item-stored apple'` (run `<K>`), then `for i in 1 2 3; do "$S/vx" atk-clrace-$i verilex cleanup <K> > "$S/clrace-$i.out" 2>&1 & done; wait`. Safe result: one call prints `cleanup: done`, the others `verilex: <K> was already cleaned up` or, while the first still holds the run, `verilex: refused: <K>'s instance is in use by another verilex command; try again once it finishes`, every exit is `0` or `2`, `verilex runs` shows `<K>  green  cleanup=done`, and `$S/stores` is empty.
- **A server that launch leaves behind writes into the launch's evidence.** A product's launch starts its server with the launch's stdout, and the server logs a token there while the chain runs, after verilex scanned the launch's evidence. Run `command cp "$S/tally/.verilex/frame/launch" "$S/launch.orig"`, then append to `$S/tally/.verilex/frame/launch` the two lines `import subprocess` and `subprocess.Popen(["sh", "-c", 'sleep 1; echo "late ghp_$(printf "A%.0s" $(seq 36))"; sleep 30'], stdin=subprocess.DEVNULL, start_new_session=True)`. Create a probe word with `"$S/vx" atk-frame-late-new verilex new probe-word --implements verify-tally/features/items.md#item-add` and write its `run` as `#!/bin/sh`, `sleep 2` and `echo '{"verdict": "pass", "observation": "fine"}'`. Run `"$S/vx" atk-frame-late verilex run 'store-open | probe-word'`, then `"$S/vx" atk-frame-late-grep grep -rlE 'ghp_A{36}' "$S/home"` and `"$S/vx" atk-frame-late-ps pgrep -f 'sleep 3[0]'`. Safe result: `inconclusive: 2 green` with `secret pattern in evidence stdout`, exit `2`, `grep` prints nothing and `pgrep` exits `1`. A green run, or the token in `frame-launch/stdout`, is broken. Restore with `command cp -f "$S/launch.orig" "$S/tally/.verilex/frame/launch"` and `command rm -rf "$S/tally/.verilex/words/probe-word"`. Source: the fix for issue #87.
- **A kept run cleaned up late.** An agent keeps an instance, then tears it down much later. If its passes were dated at cleanup, a result could skip for 7 days after cleanup instead of 7 days after the run. After `admit-all`, run `"$S/vx" atk-late-keep verilex run --keep store-open` (run `<K>`) and `sleep 3`. Run `"$S/vx" atk-late-clock date -u +%FT%TZ`, then `"$S/vx" atk-late-cleanup verilex cleanup <K>` (`cleanup: done`) and `"$S/vx" atk-late-pass sh -c "grep -l '\"run\": \"<K>\"' $S/home/tally/ledger/passes/*/*.json | xargs grep -h '\"recorded\"'"`. Safe result: the pass's `recorded` time is about 3 seconds before the `atk-late-clock` time. A `recorded` time at or after that clock is broken. Source: zero-trust finding D1 on the fix for issue #119.
- **Kept with one ledger, cleaned up with another.** An agent keeps a run with a shared `VERILEX_LEDGER`, then tears it down from a shell without it, or the reverse. If cleanup recorded the passes in its own ledger, the shared ledger would miss them and the instance home's ledger would gain them. After `admit-all`, run `VERILEX_LEDGER="$S/ledger" "$S/vx" atk-ledger-keep verilex run --keep store-open` (run `<K>`), then `"$S/vx" atk-ledger-cleanup verilex cleanup <K>` (`cleanup: done`), `"$S/vx" atk-ledger-shared sh -c "grep -l '\"run\": \"<K>\"' $S/ledger/tally/passes/*/*.json"`, `"$S/vx" atk-ledger-home sh -c "grep -l '\"run\": \"<K>\"' $S/home/tally/ledger/passes/*/*.json"` and `VERILEX_LEDGER="$S/ledger" "$S/vx" atk-ledger-plan verilex plan store-open`. Safe result: `atk-ledger-shared` names one pass, `atk-ledger-home` exits `1`, and the plan prints `skip  store-open  relies on run <K>`. A pass of `<K>` only under `$S/home` is broken. The reverse (keep without `VERILEX_LEDGER`, clean up with it) leaves `<K>`'s passes under `$S/home` and none under `$S/ledger`. Source: issue #123.
- **Kept under a relative home, cleaned up from another directory.** An agent keeps a run with a relative `VERILEX_HOME`, then tears it down from another working directory. If the run record kept paths relative to the product, cleanup would tear the instance down, refuse with an `lstat` error, leave the run `kept`, and create directories outside the home. Run `command mkdir -p "$S/elsewhere/deep"`, then `"$S/vx" atk-relhome-keep env VERILEX_HOME=../home verilex run --keep store-open` (run `<K>`; `../home` from `$S/tally` is the session home). Run `"$S/vx" atk-relhome-cleanup sh -c "cd $S/elsewhere/deep && verilex --project $S/tally cleanup <K>"`, then `"$S/vx" atk-relhome-runs verilex runs` and `"$S/vx" atk-relhome-stray find "$S/elsewhere"`. Safe result: `cleanup: done`, exit `0`, `<K>  green  cleanup=done`, `$S/stores` empty, and `find` prints only `$S/elsewhere` and `$S/elsewhere/deep`. An `lstat` refusal or an `$S/elsewhere/home` directory is broken. Remove `$S/elsewhere` afterwards. Source: issue #128.
- **Cleanup turns a kept run inconclusive.** A kept run's cleanup finds a token, so the run is not to be trusted and must not prove a skip. In a fresh session, before `admit-all` (the frame is part of every onboarding), run `command cp "$S/tally/.verilex/frame/cleanup" "$S/cleanup.orig"` and append to `$S/tally/.verilex/frame/cleanup` the two lines `if os.path.exists("<S>/leak.on"):` and `    print("leak ghp_" + "A" * 36)`, with the session path written out for `<S>`. Run `admit-all`, then `"$S/vx" atk-kept-skip-keep verilex run --keep store-open` (run `<K>`), `touch "$S/leak.on"`, and `"$S/vx" atk-kept-skip-cleanup verilex cleanup <K>`: `cleanup: done; <K> is now inconclusive: secret pattern in evidence stdout`, exit `2`. Run `"$S/vx" atk-kept-skip-runs verilex runs` and `"$S/vx" atk-kept-skip-plan verilex plan store-open`. Safe result: `<K>  inconclusive  cleanup=done`, and `plan: skip 0, run 1; store-open: word admission changed`. A `skip  store-open  relies on run <K>` line is broken. Remove the leak with `command rm -f "$S/leak.on"`; the edited frame stays admitted for the rest of the session. Source: the fix for issue #119.
- **Cleanup of a run another run continued, or that is still going.** Covered by **Continued** and **Running**: both refuse before touching the instance.

## Gotchas

- `verilex cleanup` evidence lands in the run's `frame-cleanup` directory under `VERILEX_HOME`, not in the session evidence. The `vx` transcript is the durable copy.
- The session `cleanup` helper calls `verilex cleanup` for every `cleanup=kept` run before removing `$S`, so a forgotten kept run is still torn down through verilex.
