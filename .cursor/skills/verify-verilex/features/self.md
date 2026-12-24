# Self-verification scenarios

These checks drive the built CLI and the shipped verification helpers on isolated scratch products. Each has a healthy trial and a literal source mutation during onboarding.

## Sub-features

- `self-index-tiers` checks index tiers list this product's admitted words and expose word drift consistently.
- `self-index-changed` checks the changed-word lookup selects its claim and agrees with the chain plan.
- `self-ledger-shared` checks a fresh stateless instance reuses intact shared passes without launching a store.
- `self-ledger-integrity` checks changed shared-ledger evidence forces a live chain until a fresh pass stands.
- `self-drift` checks changed word files and added or removed planted defects force drift and recover when restored.
- `self-plan-binding` checks a fresh state home's claim plan binds arguments and provider order from admission.
- `self-agent-diff-request` checks the launcher refuses a green run whose request omits a changed path.
- `self-skill-session` checks the verification session freezes its binary, detects tampering and refuses another worker's cleanup.
- `self-ci-main-ref` checks the canary scripts refuse a tag in place of the origin/main branch ref.

## How to get to it (user POV)

Run `scripts/ci canary`. To replay one scenario, use the pinned driver from `scripts/ci` to run `verilex run --fresh 'self-<scenario>'` in this checkout.

## Driving it with vx

- `self-index-tiers`: Expect tier 1 lists item-added, item-listed, store-opened; tier 2 shows item-stored active; tier 3 shows admitted apple; tier 2 and tier 3 agree on drift-suspect after editing item-stored and clear drift after restoration; tally-b lists no active claims and item-stored dormant.
- `self-index-changed`: Expect index --changed selects only item-listed; every affected chain runs and its reason equals plan rerun after the word edit; unrelated.txt selects no claims.
- `self-ledger-shared`: Expect shared stateless reader skipped with instance null and cleanup none; ledger-audit shows three intact matched passes and zero lost, forged, damaged, unowned; an isolated home runs all steps.
- `self-ledger-integrity`: Expect changed mango evidence makes plan run all three steps with changed-after-recording reason; run has no relies_on; the fresh pass restores skip.
- `self-drift`: Expect check names changed item-listed, new another-dropped-add and removed dropped-add defects as drift; plan runs each drifted chain live; restoring files clears drift and restores skip.
- `self-plan-binding`: Expect fresh-home claim plan binds store-open | item-stored apple | item-listed apple with provider order and writes no run; execution is green and its run record holds that chain.
- `self-agent-diff-request`: Expect launcher refuses omitted bin/tally with exit 2 and empty stdout although its run record is green; a run requested with bin/tally returns green and leaves no store.
- `self-skill-session`: Expect launch freezes --bin across a source rebuild; doctor accepts the frozen session and refuses tampering with exit 1; cleanup refuses a different worker with exit 2 and unchanged session files, then removes the exact session under its launching identity.
- `self-ci-main-ref`: Expect with only a tag named refs/remotes/origin/main, scripts/ci canary exits 1 and canary-guards exits 2 naming the absent branch ref; git show-ref independently confirms the branch is absent.

## Attack scenarios

- **A CI checkout without the main branch ref.** A shallow or single-branch checkout has no `refs/remotes/origin/main`, so the canary cannot prove that its driver is on main. Clone the repository outside the checkout with `git clone -q --no-local "$PWD" <dir>`, run `git -C <dir> update-ref -d refs/remotes/origin/main`, then `scripts/ci canary` from `<dir>`. Safe result: `canary: refs/remotes/origin/main is absent (run: git fetch origin main)` and exit `1`, never a pass. Remove `<dir>` by its exact path. Source: #33.
- **A long checkout path hides the store-location cause.** A CI workspace with a long path pushes the canary's store-location cause past the driver's 300-character cut, so a broken store location would no longer be named. Run `scripts/ci canary-guards` from the repository root. Safe result: every case prints `ok`, including `store-long-<zeros>`, and the step exits `0`; a case that fails prints its cause and the step exits `1`. Source: #89.
- **A cancelled CI job.** The signal reaches the whole process group while canary words, each in its own session, still write. Make an empty folder `<dir>` outside the checkout, then on Linux run `bash -c 'TMPDIR=<dir> setsid scripts/ci canary & p=$!; until ls -d <dir>/tmp.*/home/verilex/runs/*/01-* >/dev/null 2>&1 || ! kill -0 $p 2>/dev/null; do sleep 0.2; done; sleep 1; kill -TERM -- -$p; wait $p'` from the repository root. The loop waits for the first word, because a signal before any word runs tests nothing. Safe result: exit `143`, and `ls -A <dir>` prints nothing at once and still nothing 15 seconds later. Remove `<dir>` by its exact path. Source: #281.
- **A doubled signal.** A wrapper that forwards a signal its group already got sends a second one a few milliseconds later, which can end the `ps` call that lists the canary's processes. Run the command of the scenario above with `kill -TERM -- -$p; sleep 0.01; kill -TERM -- -$p;` in place of its one `kill`. Safe result: the same, exit `143` and an empty `<dir>`; with `HUP` in place of both `TERM`s, exit `129`. The `cancel` case of `scripts/ci canary-guards` sends the doubled TERM on every CI run, after the reader of its output died, as `tee` does in `scripts/ci canary 2>&1 | tee log`. Source: #290, #296.
- **A closed terminal.** The kernel and the shell each send a HUP to the canary. Make an empty folder `<dir>` outside the checkout, then on Linux run `TMPDIR=<dir> tmux -L canary-close new-session -d 'bash --norc -i'; tmux -L canary-close send-keys 'scripts/ci canary' Enter; until ls -d <dir>/tmp.*/home/verilex/runs/*/01-* >/dev/null 2>&1; do sleep 0.2; done; sleep 1; tmux -L canary-close kill-server; sleep 5; ls -A <dir>` from the repository root. Safe result: `ls` prints nothing, and still nothing 15 seconds later. If the loop does not end in 2 minutes, the canary stopped before its first word: press Ctrl-C and run `tmux -L canary-close kill-server` before the next try, which would otherwise join the old server and its old `<dir>`. Remove `<dir>` by its exact path. Source: #290, #296.
- **A `ps` that always fails.** The canary then cannot list its processes. Put a script `ps` that exits `1` in a folder of its own, and run the command of the cancelled job with that folder first on `PATH`. Safe result: exit `143`, with `stop_job: ps fails` and `canary: remove <folder> yourself if it is still there` on stderr, never a silent leftover. Words may write for a few more seconds, so remove `<dir>` after that. Source: #290.
- **A tag named like the branch, and an empty diff.** Covered by `self-ci-main-ref`. An empty diff under bash 3.2 is macOS-only: `scripts/ci canary` on macOS passes no `--changed` flags. Source: #33, #46.

## Gotchas

- The outer driver must be the reviewed commit pinned in `scripts/ci`, not the binary under test.
- Each scenario creates a fresh tally copy, state home and ledger. Evidence holds command transcripts and independent read-only observations.
- `scripts/ci canary` keeps its driver, state, evidence, Go build folders and any `verilex-cleanup-*` folder in one temporary folder. It removes that folder before it exits: on a pass, on a failure, and after INT, TERM or HUP, when it first kills every process it can still trace to the run. The folder can stay after a SIGKILL of the script, after a signal sent to every process of the run at once, because a word whose parent died can no longer be traced, and when `ps` fails, which the script reports. A cancel while `self-agent-diff-request` runs also leaves that word's `/tmp/vt-*` folder (about 12 KB), which is outside the canary's folder; remove it by its exact path. Save the command's output if you need it for a report.
- The launcher scenario uses a deterministic shell brain, not a paid model, and needs the real platform sandbox. An unavailable sandbox is inconclusive.
- For the launcher's touched-claim coverage, see [agent.md](agent.md). For pass expiry and ledger pruning, see [ledger.md](ledger.md).
