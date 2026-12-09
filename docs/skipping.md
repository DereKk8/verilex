# Proof stamps and skipping

## What a stamp covers

Every word result carries a proof stamp: a fingerprint of everything the result depended on.

- the word's own directory (`word.md`, `run`, its `admission.json` and anything beside them, with the permissions verilex records, below);
- for a word that proves a claim, the seal of its onboarding decision (`word admission`), so onboarding runs its chains live once more;
- the fingerprint of the claim version the word proves, so a pass is evidence only for that version, and the claim's sources, so the first run after a re-map is live;
- everything in `.verilex/words/` outside word directories (helpers words share), `.verilex/config.yaml` and `.verilex/frame/`;
- the paths in the word's `inputs` and the values of the variables in its `env`;
- the verilex executable;
- the stamp of the step before it, so a change anywhere upstream reaches every later word.

Permissions in a stamp follow verilex's rule, which starts from what Git records, so checkouts that differ only by umask share a stamp. Git records only whether owner execute is set, so a file with owner execute counts as `0755` and a file with no execute bit as `0644`. verilex keeps two things Git does not record: group or other execute bits when owner execute is absent (`0654` is not `0644`, because root or a non-owner can execute it), and a file's set-user-ID, set-group-ID and sticky bits (Git never sets them, and a set-user-ID binary runs as another user, so a proof stamp also records the owner and group of a set-user-ID or set-group-ID file, whether group execute is set, and whether exec applies the bits for verilex: not under `no_new_privs`, on a `nosuid` mount; when verilex cannot tell, or on Linux when a tracer is attached, such a file has no stamp and its chain runs live). Write bits and directory modes do not count. Each file in the stamp also records whether verilex's effective user, groups and capabilities can execute it, as the kernel decides for an exec, with ACLs and `noexec` mounts. So a green recorded by a user who could run a file is never reused by a user who cannot, for example a group member after `chmod g-x` while owner execute stays, a process whose real user is root and whose effective user is not, or the same user after it loses an ambient `CAP_DAC_OVERRIDE`. On Linux the check is `faccessat2` with `AT_EACCESS`. Where the kernel has no `faccessat2` (Linux before 5.8, or a seccomp filter that refuses it), verilex falls back to `access(2)`, which answers for the real user and, for a user other than root, without capabilities. verilex uses it only when the real and the effective user are the same and the process holds no `CAP_DAC_OVERRIDE` or `CAP_DAC_READ_SEARCH` that `access(2)` leaves out. Otherwise verilex refuses every command, exit `2`, and names the file it cannot check. The cost: users who differ in whether they can execute a file do not share a green, and the first run after upgrading to this rule is live once for each chain.

## When a chain is skipped
<!-- claims: chain-skipped -->

After a run that is not inconclusive, verilex records each green word as a pass in [the ledger](#the-shared-ledger), keyed by the chain prefix that ends in that word. A later `verilex run` skips the chain only when every word is admitted (see [the word lifecycle](word-lifecycle.md)) and a pass stands for every word's stamp: it proved the claim version the word pins, its evidence still exists and meets the evidence contract, and it was recorded less than 7 days ago. A skipped run launches nothing and names the run it relies on:

```
$ verilex run 'store-open | item-stored apple | item-listed apple'
green: 3 green, skipped: stamps match run 1767225600-a1b2c3d4e5f6; run 1767225900-d4e5f6a7b8c9
```

Anything missing or unclear runs the chain live: a word without `inputs` or with an empty `inputs` list, an input that is missing, an unreadable ledger, a pass that does not stand (see [the shared ledger](#the-shared-ledger)), evidence that is gone, a green result 7 days old or older, a stamp that changed while the run was going. A **provisional** or **drift-suspect** word, or one whose admission record or grouping file cannot be read, also runs the chain live, however well its stamp matches: its results are still recorded, but none is trusted until the word is admitted and unchanged. Skipping is all or nothing, because each run starts from a fresh instance: a word that has to run needs the effects of every word before it, and every word after it depends on its new result. `--keep` and `--fresh` always run live. `--json` names the first reason a chain ran live in `rerun`, for example `item-listed apple: provisional; only admitted words are skipped`.

A stamp covers only what it lists. A word that reads anything else (another file, a service, a tool's version) must declare it in `inputs` or `env`, or leave `inputs` out (or empty) so it is never skipped.

## List unproven claims

`verilex stale` checks every current grouped claim, including dormant claims and claims without a word. It uses the same word selection, argument binding and dependency order as a claim plan, then the exact skip decision shared by `plan` and `run`. Each claim is checked on its own planned chain, including providers. A missing or stale provider therefore lists dependent claims too, even when their own words have matching passes.

```
$ verilex stale
unproven  item-listed: item-listed apple: word changed
```

The command prints one line per claim whose chain cannot be skipped, with the first reason: a changed stamp, expired or missing proof, or a provisional or drift-suspect word. `unproven` means the recorded proof cannot skip that chain now, not that the product failed. A chain that cannot be planned (for example missing arguments or a word), or an unreadable ledger, prints `inconclusive` instead. The sweep continues through other claims. It launches nothing and writes no state, ledger, stamps or usage records.

Exit codes are `0` when nothing is stale (including an empty claim set, with no output), `1` when some claims are unproven, and `2` when at least one claim could not be decided or the command was refused. Exit `0` is not a new live product verdict. Without arguments for a provisional word, run a chain that binds them before the sweep can decide that claim. The sweep reads only declared stamp inputs. It cannot detect an undeclared dependency, or changes to external configuration or images that no stamp fingerprints. Use `plan` or `run` with `--changed` for those changes.

## The shared ledger

The ledger is a directory of passes that every verilex instance pointed at it reads and writes. By default it is `~/.local/state/verilex/<project>/ledger/` (under `VERILEX_HOME`). With `VERILEX_LEDGER` set, it is `$VERILEX_LEDGER/<project>/`. A relative `VERILEX_HOME` or `VERILEX_LEDGER` is taken from `$PWD` when `$PWD` names the working directory, as a shell's `cd` sets it, so `..` under a symlinked directory leads to the symlink's parent. When `$PWD` is unset or names another directory, as a launcher that sets only the working directory leaves it, it is taken from the physical path. Point stateless instances, each with a state home of its own, at one shared directory, and they keep the skip savings: a pass one instance records skips the same chain on every other. A `--keep` run records its passes at `verilex cleanup <run>`, in the ledger the run itself used, whatever `VERILEX_LEDGER` cleanup runs with. A run whose record holds passes but names no ledger, kept by a verilex from after kept runs began to wait for cleanup and before they recorded their ledger, records them in cleanup's own ledger. A run kept by an older verilex recorded its passes in its own ledger when it ran, so cleanup records none. [Where the ledger lives](ledger-placement.md) records why the ledger is a directory and not a single in-repo file or a service, with measurements.

Each pass is one file, `passes/<slot>/<stamp>.<digest>.json`, beside its own copy of the step's evidence under `evidence/`. It records the claim version the word proved, the stamp and every fingerprint behind it, the observation, the sha256 of the word's result object, when it was recorded, the run that recorded it and the run that launched the instance it drove. verilex only adds pass files and never edits one. So concurrent runs that prove one step each add a pass of their own: no pass is lost, and no two are mixed into one. Recording a step drops every pass in the ledger that is 7 days old or older by the record, with its evidence. The age is the time in the pass's record against the storage's own clock, so a writer whose clock runs ahead cannot drop younger passes; the record time itself comes from the writer that recorded it. If the storage's clock cannot be read (a read-only ledger directory), that run prunes nothing. It also removes the temporary entries a crashed writer left that are over a day old, and only under the names verilex gives them (`.tmp-<digits>`, `.tmp-clock-<digits>`). Pruning follows no symlink, not even one a co-writer swaps in while it runs, so it never deletes outside the ledger's real directories.

Only a green step of a run that is not inconclusive and that launched its own instance becomes a pass. A run kept with `--keep` records its passes only when `verilex cleanup <run>` tears its instance down and leaves the run not inconclusive, because tearing the instance down can still turn the run inconclusive. A kept run that is never cleaned up, or that another run continues, records no pass. A pass is dated when its run proved the step, not when cleanup recorded it, so a kept run cleaned up late never stretches a result past 7 days: a result already 7 days old at cleanup records no pass. Its evidence must also meet the evidence contract: exit code 0 and a result that reports `pass` with a second observation. A reader trusts no file, so a pass stands for a step only when:

- its content matches the digest in its name;
- it proved the claim version the step's word pins now, never another version;
- the run that recorded it launched the instance it drove;
- its copy of the evidence still exists, its result object is unchanged, and it still meets the evidence contract;
- it was recorded less than 7 days ago.

Otherwise the chain runs live and names the first reason, for example:

```
$ verilex plan 'store-open | item-stored apple | item-listed apple'
plan: skip 0, run 3; item-stored apple: the pass from run 1767225600-a1b2c3d4e5f6 misses the evidence contract: pass without a second observation
```

The digest catches a damaged or hand-edited pass, not a deliberate forgery: anyone who can write the ledger directory can write a pass that stands. Give write access only to the instances that run verilex. The first run after upgrading from a version that kept `runs/ledger.json` runs live, because that file is no longer read.
