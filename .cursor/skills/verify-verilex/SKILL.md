---
name: verify-verilex
description: "Drive the verilex CLI as its users do, against a disposable copy of the tally sample product with an isolated VERILEX_HOME; use when proving verilex behavior (run, plan, claim plans, --continue, run tickets and profiles, words, claims, onboard, index, runs, usage, cleanup, new, propose, admit, gap, check, the three verdicts, missed-claim warnings, quiet output, parallel runs, the shared ledger across stateless instances, and the verilex-agent launcher) on a fresh or a given verilex build."
---

# Verify verilex

verilex's user surface is its CLI. A user runs `verilex <command>` inside a product checkout that has a `.verilex/` directory. This skill gives that user a throwaway product: a copy of `tests/fixtures/tally/` (a made-up inventory CLI with its own words, frame and verify skill). Every proof drives the CLI on that copy, never Go internals, and depends on no verilex words, claims or harness. Read [the feature map](features/README.md) before choosing a path.

The binary under test is pinned at launch. A frozen known-good build can verify a development build by passing `--bin`. One build never verifies itself in that setup: whatever drives this skill is not the binary given to `launch`.

All commands below run from the repository root. `S` is the session directory that `launch` prints.

## Launch

```bash
.cursor/skills/verify-verilex/scripts/launch                     # build ./cmd/verilex from this checkout
.cursor/skills/verify-verilex/scripts/launch --bin /path/to/verilex   # pin a given binary instead
```

With `--bin PATH` (or `--bin=PATH`), a path that is not an executable file, an empty one included, exits `2` and creates no session. A launch whose build or copy fails removes what it made. Ready when it prints three lines: `session: <S>`, `binary: <source> (<sha256>)` and `evidence: <dir>`. Launch creates, under `${TMPDIR:-/tmp}`:

| Path | Holds |
|---|---|
| `$S/bin/verilex` | a copy of the binary under test (a later rebuild cannot change the session) |
| `$S/tally/` | the scratch product; every command runs from here |
| `$S/home/` | `VERILEX_HOME` for the session: runs, ledger, proposals |
| `$S/instances/<name>/` | `VERILEX_HOME` of a stateless instance, created on first use with `VX_INSTANCE=<name>` |
| `$S/ledger/` | a shared ledger, when a recipe sets `VERILEX_LEDGER="$S/ledger"` |
| `$S/stores/` | tally stores (instances); `TALLY_STORES` points here |
| `$S/config/` | `XDG_CONFIG_HOME` for the session: user profiles live in `$S/config/verilex/profiles.yaml` |
| `$S/vx` | the session's capture helper (see Drive) |
| `$S/session`, `$S/owner`, `$S/worker` | session identity, binary source and sha256, launching worker |

Launch builds no server: verilex is a short-lived CLI, so each command is its own process. The scratch product needs `python3`; building needs `go`. Teardown is [Cleanup](#cleanup).

## Doctor

```bash
.cursor/skills/verify-verilex/scripts/doctor "$S"
```

Read-only. It prints `doctor: ok` and the session, binary source, sha256, kept store count and evidence path, plus `vcs.revision` and `vcs.modified` when `go` is on `PATH` and the binary carries Go build information. It prints `doctor: FAIL <reason>` and exits 1 when `$S` is not a verify-verilex session (its `session` and `owner` files are missing or disagree), the binary changed since launch or does not answer `--help`, `VERILEX_HOME` is not inside the session, `$S/config` is missing, the product is not tally, `python3` is missing, or files under `~/.local/state/verilex/tally` changed since launch (something escaped `VERILEX_HOME`). Run it first, and again whenever a result looks off. Never drive a session the doctor fails or that this run did not launch.

## Drive

```bash
"$S/vx" <label> verilex <command> [args...]
"$S/vx" <label> <any read-only command>      # a second observation
```

`vx` runs the command from `$S/tally` with `VERILEX_HOME=$S/home`, `TALLY_STORES=$S/stores`, `XDG_CONFIG_HOME=$S/config` and `$S/bin` first on `PATH`, so `verilex` is the pinned binary. `VX_INSTANCE=<name> "$S/vx" ...` plays a stateless instance instead: its `VERILEX_HOME` is `$S/instances/<name>`. Concurrent `vx` calls never share an evidence directory, so a recipe may start several with `&`. Calls started at once may carry the same number under different labels, so cite evidence as `NNN-<label>`. Extra environment passes through: `TALLY_DEFECT=drop-adds "$S/vx" ...`. It prints the command, stdout, stderr (prefixed `stderr| `) and `exit N  evidence: <dir>`, and exits with the command's code. `vx` refuses, exit `2`, when `VERILEX_LEDGER` or `VERILEX_USAGE_LEDGER` points outside `$S`, so an operator's own shared ledger or usage ledger never gets session runs. Labels are short kebab-case names for the proof step: `vx` refuses, exit `2`, a label with anything but letters, digits, `.`, `_` and `-`, one that starts with `.`, or one over 200 characters. It also refuses a `VERILEX_LEDGER` or `VERILEX_USAGE_LEDGER` that holds `..`. Relative paths resolve in `$S/tally`, so pass absolute paths for anything else: verdict files, `--project`, and repository files as `"$PWD/tests/..."`. `vx` adds `$ command` and `exit N` lines to its stdout, so read `<evidence>/NNN-<label>/stdout` when a step needs to parse JSON. Write file commands in recipes as `command rm`, `command cp` and `command mv`: some interactive shells alias them to prompting forms (`rm -I`), which silently skip the change in a non-interactive call. The feature files hold the exact commands per feature.

## Evidence

Each `vx` call writes `${TMPDIR:-/tmp}/verify-verilex-evidence/<session id>/NNN-<label>/` with `command`, `env`, `stdout`, `stderr` and `exit`. `session` beside them names the binary and its sha256. Evidence is meant to be shared, so `env` keeps the values of only the reproduction controls `TALLY_DEFECT`, `TALLY_SIMULATE_LOCK`, `TALLY_ADOPT_STORE`, `VX_INSTANCE`, `VERILEX_LEDGER` and `VERILEX_USAGE_LEDGER`. Any other inherited `TALLY_*`, `VERILEX_*` or `VX_*` variable appears as `NAME=<withheld>`, and the `VERILEX_HOME` and `TALLY_STORES` that `vx` replaces do not appear. The session needs no credential: [secrets.json](secrets.json) declares none.

Proof standards:

- Drive the real user path: the `verilex` CLI in a product checkout. Never call Go packages or edit `$S/home` by hand to reach a state. The one exception is the record edit in cleanup.md's "A kept run whose record names no ledger" scenario.
- Every proof is the action plus a second observation from another `vx` call: `verilex runs`, `verilex words`, `verilex plan`, a file under `$S/home` or `$S/tally`, or `ls "$TALLY_STORES"`. A verdict line alone is not proof.
- Check side effects alongside the printed line: run records, ledger skips, onboarding records, `grouping.yaml`, packets, `admission.json`, gap notes, stores created and removed.
- A refusal is proved by its stderr, exit `2`, and an unchanged second view (no new run in `verilex runs`, an unchanged store).
- verilex's own evidence paths (`$S/home/tally/runs/...`) vanish at cleanup. Copy what the proof needs first: `"$S/vx" <label> cat <path>`.
- Record the feature file and sub-feature id with each proof. Report a path you could not reach with its attempted command and unmet precondition; never report it as verified through another path.

## Report

Every verification run ends with one report, in this order:

1. The binary under test: the `binary:` line of `launch` and the doctor's `vcs.revision`.
2. One line per proof: the feature file and sub-feature id, the `NNN-<label>` evidence directories of the action and of its second observation, and the observed result.
3. One attack line per scenario tried, for every feature exercised: `attack: <feature>/<scenario> | how: <exact command> | result: <observed> | safe: held` or `safe: broken`. Try at least the top-ranked scenario of each feature the run exercises.
4. Paths not reached, each with the attempted command and the unmet precondition, and scenarios not tried, each with why.
5. The evidence directory, checked after cleanup.

A report with no attack lines is not a pass: a verifier that only watched the happy path did not try to break anything. A `safe: broken` line is a found product bug for the user, with its reproduction. Never soften it or report it as skipped. A scenario the harness cannot try is a harness gap, not a pass.

## Cleanup

```bash
.cursor/skills/verify-verilex/scripts/cleanup "$S"
```

It tears down every run that `verilex runs` shows as `cleanup=kept` with `verilex cleanup <run>` (captured as evidence), then restores write permission under `$S` (a word may leave read-only evidence) and removes `$S`. It exits `1` when a `verilex cleanup` fails or `verilex runs` cannot list a home, and prints `cleanup: FAIL could not remove $S ...` with exit `1` when files remain, such as evidence another user owns; remove those with `unshare --map-auto --map-root-user rm -rf <exact path>`. It refuses with exit `2` and removes nothing when `$S/worker` (written by `launch` from `scripts/worker-id`) differs from the caller, so only the worker that launched a session cleans it up. `launch` and `cleanup` also exit `2` when there is no worker identity (`VERIFY_VERILEX_WORKER` or `CLAUDE_CODE_SESSION_ID`), because an OS session id can be shared by workers. Set `VERIFY_VERILEX_WORKER` to a name unique to this worker. Name each session by its exact path; never loop over `${TMPDIR:-/tmp}/verify-verilex.*`. It kills no process: verilex leaves none running, but a run held by `hold-word` keeps waiting, so release every held run (`touch "$S/hold/<run>.go"`) before cleanup. It keeps the evidence directory and fails if that directory is gone. Delete `${TMPDIR:-/tmp}/verify-verilex-evidence/<session id>` yourself once the proof is reported.

## Traps

Each feature file lists its own gotchas. These traps cross features:

- Provisional words never skip, and `--continue` refuses a kept instance whose history holds one. Run `admit-all` first.
- The first run after onboarding is live (`word admission changed`), because each onboarding decision's seal is part of every stamp.
- Only variables in a word's `env` enter its stamp. Probe frame-only variables such as `TALLY_ADOPT_STORE` with `--fresh`.
- `verilex check` exits `0` whatever drift it reports. `verilex plan` exits `2` for an inconclusive claim plan, else `0`. A refusal of either exits `2`. Read stdout.
- `verilex runs` sorts by run id, so two runs in the same second are out of time order. Use the id a command printed.
- Edits to `$S/tally` (words, claims, `config.yaml`, the tally feature map) change stamps, versions or cause drift. Restore them before the next recipe.
- Concurrent runs need their output in a file (`> "$S/x.out" 2>&1 &`), and only quick runs may be `wait`ed for in the call that started them. Kill a run only through `$S/bin/verilex` in `/proc/<pid>/exe`, never by name.
- Skipped steps rely on the ledger's own copy of the evidence, under `<ledger>/evidence/`, not on the run's directory.
- The tally words prove claims, so a feature-map edit causes drift when it changes anything outside code spans in a sub-feature's text (the `Sub-features` entry and the step that opens with its id): an id, a requirement sentence, other prose (dated sentences and run history included) or anything inside a fenced block (backtick or `~~~`, or a block right after the step). Inline command edits and text outside every sub-feature flag nothing. Re-mapping a claim's sources or pinning new prose makes its admitted words drift-suspect until they are onboarded again, and another claim covers a sentence only through a word onboarded for its current version and sources (see [claims.md](features/claims.md)).

## Helpers

All live in `.cursor/skills/verify-verilex/scripts/` and are executable.

| Helper | Use |
|---|---|
| `launch [--bin PATH]` | create a session; prints `session:`, `binary:`, `evidence:` |
| `doctor SESSION` | read-only health check |
| `"$S/vx" LABEL CMD...` | run one command in the session and keep its transcript (wraps `capture SESSION LABEL CMD...`) |
| `admit-all SESSION` | baseline for skip, plan and `--continue`: two green runs of `store-open \| item-stored apple \| item-listed apple`, then `onboard` for all three words; prints each onboarding's second line, then `admitted words: 3`. Run it once per session. |
| `snapshot SESSION` | read-only sha256 of every file in `$S/tally`, `$S/tickets` and `$S/config`; diff two snapshots to prove nothing changed |
| `hold-word SESSION [--remove]` | install (or remove) `store-held`, a probe word that holds its run until `touch "$S/hold/<run>.go"`, so several runs are in flight at once |
| `ledger-audit LEDGER HOME...` | audit a ledger against the run records of the homes that wrote it, without verilex code: prints `forged:` and `lost:` lines, then `proven`, `passes`, `intact`, `matched`, `lost`, `forged`, `damaged` and `unowned` counts and `passes per slot:`; exits 1 on any lost, forged or damaged pass, and 2 when a run record cannot be read |
| `reseal PASS FIELD=VALUE...` | rewrite fields of a ledger pass under the name its new content earns, as another writer of a shared ledger would; a VALUE that parses as JSON is stored as JSON (quote a digit-only string: `x='"1"'`); writes the new pass, removes the old one when its name changed, and prints the new path |
| `no-fchmodat2 CMD...` | run a command with `fchmodat2` failing as on a Linux kernel before 6.6; the filter passes to every child, and the helper exits `2` when seccomp is unavailable (Linux only; on 64-bit MIPS it blocks the n64 number only) |
| `swap-at-chmod SESSION NAME KIND CMD...` | run verilex under `gdb` and swap the run's `NAME` (`run.json` or `run.lock`) for a `KIND` (`symlink` or `hardlink`) to `$S/chmod-outside` at verilex's first chmod of it; logs to `$S/swap-at-chmod.log` (Linux x86_64 only) |
| `kill-when SESSION FILE TEXT` | SIGKILL the session's `verilex` as soon as FILE, a regular file, holds TEXT; start it in the background before the command it kills. It spares every `verilex` that started before it, but start no other in that session until it exits; prints `killed: <pid>`, and exits `1` when verilex ended first (Linux only) |
| `cleanup SESSION` | tear down kept instances of every state home and the session, keep evidence |
