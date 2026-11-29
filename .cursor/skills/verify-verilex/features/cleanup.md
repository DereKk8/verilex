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
- **Cleanup of a run another run continued, or that is still going.** Covered by **Continued** and **Running**: both refuse before touching the instance.

## Gotchas

- `verilex cleanup` evidence lands in the run's `frame-cleanup` directory under `VERILEX_HOME`, not in the session evidence. The `vx` transcript is the durable copy.
- The session `cleanup` helper calls `verilex cleanup` for every `cleanup=kept` run before removing `$S`, so a forgotten kept run is still torn down through verilex.
