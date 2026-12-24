# Adding verilex to a project

## The .verilex directory

```tree
.verilex/
  config.yaml        `project: <name>`; optional `secret_patterns: [<regex>, ...]`, each matching a whole secret, which verilex replaces with `[redacted]` (a pattern that matches no text replaces the whole file, and any whole name it matches, with `[redacted]`; a pattern reads a file whole, so it scans only files of at most 16 MiB, and a larger evidence file makes the word `inconclusive`; so does a text on which a pattern does not finish in 60 seconds, so avoid nested repeats such as `(x+x+)+y`); optional `skills: [<dir>, ...]` (default `.cursor/skills`, `.claude/skills`, `.agents/skills`)
  frame/
    launch           prints `{"instance": <anything>}` on stdout
    doctor           exits 0 when the instance is this run's and healthy
    refresh          brings a kept instance up to the current checkout, keeping its states; needed only by `verilex run --continue`
    cleanup          removes what this run launched
  words/
    <word>/
      word.md        contract (YAML frontmatter) and a short description
      run            the executable word
      admission.json  written by `verilex admit` for a word without a claim
  claims/
    <claim>.yaml     a claim (see Claims)
  profiles.yaml      run ticket defaults and named profiles, optional (see Run tickets)
  grouping.yaml      written only by `verilex onboard` (see Onboarding)
  gaps/              notes from `verilex gap` for the verify skill's owner
```

## Environment

Frame steps and words receive these environment variables: `VERILEX_RUN` (the id of the run that launched the instance, which a continuing run keeps; label everything you launch with it), `VERILEX_INSTANCE` (the launch's `instance`, as JSON; `null` if launch failed), `VERILEX_PROJECT_ROOT` and `VERILEX_EVIDENCE` (this step's evidence directory). They also run with `PYTHONPYCACHEPREFIX` set to a directory of the run's own, so Python never loads bytecode from `__pycache__` in the checkout, which neither drift nor a stamp fingerprints. Never start Python with `-E` or `-I` in a frame step or word: both ignore that variable.

## The word contract

A word's contract:

```yaml
---
word: item-stored
promise: A named item is in the store.
args: [name]
claim: item-added@18e2db0cee8f   # the claim version it proves, as `verilex claims` prints it
entry: cli               # the entry point it exercises, one of its claim's
requires: []             # states it needs beyond its claim's, optional
provides: []             # states it makes true beyond its claim's, optional
inputs: [bin/tally]      # product paths the result depends on; omit or leave empty to never skip
env: [TALLY_DEFECT]      # environment variables the result depends on, optional
depends:                 # optional diff footprint beyond inputs and claim sources
  paths: []              # more product paths; fingerprinted, so a change cannot skip
  config_keys: []        # a diff entry config:<key> touches this word; not in the proof stamp, so a hit runs live
  images: []             # image pins; image:<pin> likewise runs live
  runbook: []            # extra runbook refs; claim sources already count, and their hashes are in the stamp
timeout: 1800            # seconds, optional
read_only: false         # optional; true when the word only observes the instance (it then provides no states)
---
```

A word without a claim lists the feature-map sections it implements instead (`implements: [verify-tally/features/items.md#item-add]`) and declares all its states itself.

## The run program

`run` receives its arguments on the command line and a state document on stdin (`run`, the same id as `VERILEX_RUN`; `instance`, `states`, `args`, `evidence`). It writes its action and observation files into its evidence directory and prints one result object on stdout, exiting `0`, `1` or `2` to match:

```json
{"verdict": "pass", "observation": "store.json lists apple"}
{"verdict": "fail", "preconditions_held": true, "detail": "tally said 'added apple' but store.json lacks apple"}
{"verdict": "blocked", "detail": "the store is locked by another process"}
```

A word's processes end with it. When `run` exits or its `timeout` ends, verilex kills the processes the word left running before it reads the evidence, so nothing the word started can change that evidence afterwards. That covers a process in the word's session or process group and one that carries the word's `VERILEX_EVIDENCE` in its environment, so a daemon that forks twice into a session of its own ends too. A process that leaves the session and also drops `VERILEX_EVIDENCE` from its environment is out of reach. On Linux, a process that is not dumpable, because it called `prctl(PR_SET_DUMPABLE, 0)` as `ssh-agent` does or runs a setuid program, hides its environment from verilex. On Linux verilex is a child subreaper, so a process the word started that outlives its parent becomes a child of verilex. A hidden child of verilex that left the word's session and process group and started while the word ran is the word's: verilex does not kill it, waits up to two seconds for it to end, and otherwise makes the word `inconclusive` with `a process the word started did not stop`. A hidden process still in the word's session or process group is killed like any other. A hidden process that is not a child of verilex, such as an `ssh-agent` another terminal starts or a daemon of a run in another verilex process, never counts. Onboarding runs up to four trials at once in one verilex process, so a hidden process one trial leaves behind can make another trial's word `inconclusive` this way; such a trial runs again on its own once the others end, and its second result counts. Before it runs again, verilex kills every process the earlier trials left behind as its children, so none of them can start a process while the trial runs alone. When verilex cannot confirm that they stopped, for example because a signal is denied, no trial runs again: each keeps its first result, so onboarding ends `inconclusive`. Only verilex's own finding runs a trial again: a word that reports `blocked` with the text `a process the word started did not stop` stays inconclusive. Anything that must outlive a word, such as the product's server, belongs in `launch`, whose processes keep running until `cleanup`. After `cleanup`, verilex kills every process that still carries the run's `VERILEX_RUN` in its environment; it cannot find one that dropped it, nor one that hides its environment. So a `launch` that starts its server with an environment of its own must keep `VERILEX_RUN` in it. verilex reads a word's evidence once, when the word ends, so write it from the word's own processes and never ask the instance to write into `VERILEX_EVIDENCE`. A process that verilex may not stop, such as a setuid program, makes the step `inconclusive` with `a process the word started did not stop`. verilex lists a word's processes on Linux and macOS; on another system it cannot, so a run ends `inconclusive` at its first word.

## A complete example

`tests/fixtures/tally/` is a complete example: a made-up inventory CLI, its verification skill, and its `.verilex/` directory with claims and the words that prove them.
