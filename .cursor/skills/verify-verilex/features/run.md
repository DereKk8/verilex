# Run a chain

`verilex run '<chain>'` checks the chain's order, decides whether every step can be skipped on proof stamps, and otherwise launches an owned instance, runs each word through the frame and cleans up. `--keep` leaves the instance alive, `--fresh` forces a live run, `--json` prints the full record.

## Sub-features

- `run-live` launches an instance, runs every word, cleans up and records the run.
- `run-refused` refuses an unknown word or a word whose `requires` (its own or those its claim pins) nothing earlier provides, before starting anything.
- `run-keep` leaves the instance alive and records `cleanup=kept`.
- `run-fresh` runs live even when every stamp matches.
- `run-json` prints the complete run record, including `rerun` (why it ran live) or `skipped`.
- `run-skip` skips the whole chain, launching nothing, when every word is admitted and every stamp matches a green result with its evidence present.
- `run-skip-invalidated` runs live again when a declared input changes or the ledger's copy of the relied-on evidence is gone.
- `run-skip-no-inputs` never skips an admitted word that omits `inputs` or declares `inputs: []`.

## How to get to it (user POV)

- Run `verilex run '<chain>' [--keep] [--fresh] [--json]` in a product checkout.

## Driving it with vx

Preconditions:

- A fresh session that passes the doctor. `run-skip` and `run-skip-invalidated` need the admitted baseline (`admit-all`). `run-skip-no-inputs` also needs a probe word with two counted uses.

- `run-live`: **Live.** Run `"$S/vx" run-live verilex run 'store-open | item-stored apple | item-listed apple'`. Output `green: 3 green; run <RUN>`, exit `0`.
- `run-live`: **Live, second view.** Run `"$S/vx" run-live-runs verilex runs` and `"$S/vx" run-live-stores ls "$S/stores"`. `<RUN>` shows `green  cleanup=done` and no store is left.
- `run-refused`: **Refused order.** Run `"$S/vx" run-refused-order verilex run 'item-stored apple | store-open'`. Stderr `verilex: refused: item-stored apple requires store, pinned by claim item-added; nothing earlier provides it`, exit `2`.
- **Refused word.** Run `"$S/vx" run-refused-word verilex run 'store-open | nope'`. Stderr `verilex: refused: unknown word 'nope'; ...`, exit `2`.
- `run-refused`: **Refused, second view.** Run `"$S/vx" run-refused-runs verilex runs`. No run was added for either refusal.
- **Keep.** Run `"$S/vx" run-keep verilex run --keep 'store-open | item-stored apple'`. The last line is ``kept: tear down with `verilex cleanup <RUN>` ``.
- **Keep, second view.** Run `"$S/vx" run-keep-store cat "$S/stores/tally-<RUN>/store.json"` and `"$S/vx" run-keep-runs verilex runs`. The store holds `{"items": ["apple"]}` and the run shows `cleanup=kept`. Tear it down with `"$S/vx" run-keep-cleanup verilex cleanup <RUN>`.
- **JSON.** Run `"$S/vx" run-json verilex run --json 'store-open | item-stored banana'`. Stdout is one JSON record with `run`, `frame` (`launch`, `doctor`, `cleanup`, each `exit: 0`), `words` with `proves` (the claim version, such as `item-added@<version>`), `entry` (`cli`), `verdict`, `reported` (the word's own `pass`), `observation` and `stamp`, `"verdict": "green"`, `"cleanup": "done"`, `"evidence_kept": true`, and `rerun` naming why it ran live.
- `run-skip`: **Skip (admitted baseline).** After `admit-all`, run `"$S/vx" run-after-admit verilex run 'store-open | item-stored apple | item-listed apple'` (live: onboarding changed every stamp), then `"$S/vx" run-skip verilex run 'store-open | item-stored apple | item-listed apple'`. Expect the second to print `green: 3 green, skipped: stamps match run <A>; run <B>`, where `<A>` is the run-after-admit id.
- `run-skip`: **Skip, second view.** Run `"$S/vx" run-skip-runs verilex runs`, `"$S/vx" run-skip-stores ls "$S/stores"` and `"$S/vx" run-skip-cleanup verilex cleanup <B>`. `<B>` shows `cleanup=none`, no store exists, and cleanup prints `verilex: <B> launched nothing; it relied on stamps`.
- **Skip JSON.** Run `"$S/vx" run-skip-json verilex run --json 'store-open | item-stored apple | item-listed apple'`. The record has `"skipped": true`, `"cleanup": "none"`, an empty `frame`, and `relies_on` on each word, whose `evidence` is the ledger's copy under `$S/home/tally/ledger/evidence/`.
- **Fresh.** Run `"$S/vx" run-fresh verilex run --fresh 'store-open | item-stored apple | item-listed apple'`. Output `green: 3 green; run <RUN>` with no `skipped`; `verilex runs` shows it `cleanup=done`.
- **Input changed.** Run `TALLY_DEFECT=none "$S/vx" run-env-changed verilex plan 'store-open | item-stored apple | item-listed apple'`. It prints `plan: skip 0, run 3; store-open: env TALLY_DEFECT changed`, so `run` would be live.
- **Evidence gone.** The ledger keeps its own copy of the evidence each pass relies on, under `$S/home/tally/ledger/evidence/`. Note the run `<X>` that `verilex plan` cites for `store-open`. Run `command mv "$S/home/tally/ledger/evidence" "$S/moved"`, then `"$S/vx" run-evidence-gone verilex plan 'store-open | item-stored apple | item-listed apple'`. It prints `plan: skip 0, run 3; store-open: evidence from run <X> is gone`. Move it back with `command mv "$S/moved" "$S/home/tally/ledger/evidence"`.
- **No inputs.** Run `"$S/vx" inp-new verilex new probe-word --implements verify-tally/features/items.md#item-add` and write `$S/tally/.verilex/words/probe-word/run` as `#!/bin/sh` plus `echo '{"verdict": "pass", "observation": "probe saw the store"}'`. Run `"$S/vx" inp-use-1 verilex run 'store-open | probe-word'` and `inp-use-2` the same way, then `propose` and `admit` `probe-word` as in [admit.md](admit.md). Run the chain once more (live: `word changed`), then `"$S/vx" inp-plan verilex plan 'store-open | probe-word'`. It prints `plan: skip 0, run 2; probe-word: declares no inputs`.
- **Empty inputs.** Add `inputs: []` under `provides: []` in `probe-word/word.md`, `propose` and `admit` it again, run the chain once, then `"$S/vx" inp-empty-plan verilex plan 'store-open | probe-word'`. It prints the same `probe-word: declares no inputs`. Restore with `command rm -rf "$S/tally/.verilex/words/probe-word"`.

## Attack scenarios

- **An input edited without changing its size or file time.** An agent edits a declared input, then a tool that keeps file times (`cp -p`, `rsync -t`, an archive restore) puts it in place. A stamp that trusted file times would give a false skip. After `admit-all` and one live run of the default chain, run `command cp -p "$S/tally/bin/tally" "$S/tally.saved"`, `sed -i 's/tiny made-up/tiny made-UP/' "$S/tally/bin/tally"` and `touch -r "$S/tally.saved" "$S/tally/bin/tally"`. Confirm with `"$S/vx" atk-mtime-stat stat -c '%s %Y' bin/tally "$S/tally.saved"` that size and time match. Run `"$S/vx" atk-mtime-plan verilex plan 'store-open | item-stored apple | item-listed apple'` and `"$S/vx" atk-mtime-run verilex run 'store-open | item-stored apple | item-listed apple'`. Safe result: `plan: skip 0, run 3; store-open: input bin/tally changed`, and the run is live (`green: 3 green; run <RUN>`, no `skipped`). Restore with `command cp -p "$S/tally.saved" "$S/tally/bin/tally"`; the plan skips again.
- **An edit to the shared word helper in the same second as the run.** An agent edits `.verilex/words/tally_word.py` and runs again at once. Python's bytecode cache judges a source file by its size and its time in whole seconds, so a same-size edit in the same second could run the old code. Before #51, words loaded caches from the checkout. In one call, run `"$S/vx" atk-same-1 verilex run --fresh 'store-open | item-stored apple'`, `sed -i 's/\$ tally /$ TALLY /' "$S/tally/.verilex/words/tally_word.py"` (same size) and `"$S/vx" atk-same-2 verilex run --fresh 'store-open | item-stored apple'`. Safe result: `$S/home/tally/runs/<RUN>/02-item-stored/actions.log` of the second run starts `$ TALLY add apple`. Restore the helper from the fixture. Source: the review of #51 (U3), fixed in #51.
- **An argument with a space.** See [verdicts.md](verdicts.md), **A selected claim that never ran ends green**. Before #47, a claim plan split `big apple` into two arguments and refused. Source: #47.
- **A state folder below a search-only parent.** Linux only: macOS still needs read access on every folder above `VERILEX_HOME`. Run `command mkdir -p "$S/so/state" && chmod 0111 "$S/so"`, then `"$S/vx" atk-so-home env VERILEX_HOME="$S/so/state" verilex run store-open` and `"$S/vx" atk-so-runs env VERILEX_HOME="$S/so/state" verilex runs`, then `chmod 0700 "$S/so"`. `vx` sets `VERILEX_HOME` itself, so `env` overrides it for the one command. Safe result: green, and `runs` lists the run. `refused: open .../so: permission denied` is broken. Source: zero-trust re-check zt-178r2 of #178 (S4).
- **A checkout path with glob characters.** A checkout folder named with `[`, `*` or `?`, beside a sibling that such a pattern matches. Before #242, verilex read the checkout path as a glob pattern, so `tally[1]` ran its sibling `tally1`'s words (a false green) and `tally[old` refused every command with `syntax error in pattern`. Run `command cp -a "$S/tally" "$S/tally1"`, `command cp -a "$S/tally" "$S/tally[1]"` and `command cp -a "$S/tally" "$S/tally[old"`, then write `"$S/tally[1]/.verilex/words/item-listed/run"` as `#!/bin/sh` plus `echo '{"verdict": "fail", "preconditions_held": true, "detail": "the own word of tally[1] fails"}'; exit 1`. Run `"$S/vx" atk-glob-run verilex --project "$S/tally[1]" run --fresh 'store-open | item-stored apple | item-listed apple'` and `"$S/vx" atk-glob-words verilex --project "$S/tally[old" words`. Safe result: the run prints `red: 2 green, 1 red` and `red  item-listed apple: the own word of tally[1] fails`, exit `1`, never `green`; `words` lists exactly the three tally words, exit `0`. Restore with `command rm -rf "$S/tally1" "$S/tally[1]" "$S/tally[old"`. Source: zero-trust review of #237 (N2), issue #242.

## Gotchas

- Provisional words never skip. A fresh session's chains always run live until `admit-all` (or `onboard`) has run.
- The first run after an admission is live: `word admission changed` after `onboard`, `word changed` after `admit` of a word without a claim. The decision's seal (or the admission record) is part of the stamp.
- Only variables in a word's `env` enter its stamp. A variable read only by the frame (`TALLY_ADOPT_STORE`) does not, so use `--fresh` to probe the frame.
- Ledger entries are keyed by chain prefix, so a shorter chain (`store-open | item-stored apple`) also skips after the longer chain was green.
- Skipping is all or nothing: `store-open | item-stored banana` runs both words live even when `store-open` alone is proven.
- The 7-day expiry cannot be reached through the CLI without waiting 7 days. Report it as not driven.
