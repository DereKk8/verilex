package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/ledger"
	"github.com/DereKk8/verilex/internal/stamp"
	"github.com/DereKk8/verilex/internal/ticket"
)

// Options shape one run.
type Options struct {
	// Keep leaves the instance running. A fresh run with Keep always runs live, because the kept
	// instance must hold every state the chain provides.
	Keep bool
	// Fresh runs the chain live even when every stamp matches.
	Fresh bool
	// Continue names a kept run whose instance this run drives instead of launching its own.
	Continue string
	// Ticket is the run's resolved ticket, carried into the plan and the run record. It never
	// changes what runs or what is skipped.
	Ticket *ticket.Ticket
	// ForceLive runs the chain live even when every stamp matches, and is the reason recorded.
	// A claim plan sets it when a diff hits a dependency the stamp does not fingerprint, so a
	// matching stamp cannot report a false green.
	ForceLive string
}

// Plan is the skip decision for one chain: `verilex plan` prints it and `verilex run` carries it
// out, so the two can never disagree.
type Plan struct {
	// Continues is the kept run whose instance the chain drives; empty for a fresh instance.
	Continues string `json:"continues,omitempty"`
	// Skip holds one decision per step.
	Skip []Skip `json:"steps"`
	// Rerun is the first reason a step runs live; empty when every step is skipped.
	Rerun string `json:"rerun,omitempty"`
	// Unreadable is a ledger read failure. The run still falls back to live execution, but a
	// read-only sweep cannot decide whether the proof stands without reading it.
	Unreadable error `json:"-"`
	// Ticket is the resolved run ticket, when one was given.
	Ticket *ticket.Ticket `json:"ticket,omitempty"`

	stamps  []stamp.Stamp
	entries []ledger.Entry
	kept    *Record
}

// Skip is one step's decision; ReliesOn names the run whose result it reuses.
type Skip struct {
	Step     string `json:"step"`
	Skipped  bool   `json:"skipped"`
	ReliesOn string `json:"relies_on,omitempty"`
}

// Skipped reports whether every step is skipped.
func (p Plan) Skipped() bool { return p.Rerun == "" }

// Decide stamps the chain and applies the one skip rule. On a fresh instance it is all or
// nothing (ledger.Reuse); on a kept instance it skips the prefix that instance already proves
// (ledger.Continue). It runs nothing. An error refuses the chain before anything starts.
func Decide(project dictionary.Project, steps []dictionary.Step, opts Options) (Plan, error) {
	p := Plan{Continues: opts.Continue, Ticket: opts.Ticket, stamps: stamp.Chain(project, steps)}
	labels, claims := make([]string, len(steps)), make([]string, len(steps))
	for i, step := range steps {
		labels[i], claims[i] = step.Label(), step.Word.Proves()
	}
	var err error
	switch {
	case opts.Continue != "" && opts.Fresh:
		return p, errors.New("--fresh would run every word again on the kept instance; run without --continue")
	case opts.Continue != "" && opts.ForceLive != "":
		return p, fmt.Errorf("%s; a kept instance cannot be reused for it: run without --continue", opts.ForceLive)
	case opts.Continue != "":
		if p.kept, err = Kept(project, opts.Continue); err != nil {
			return p, err
		}
		if p.entries, p.Rerun, err = ledger.Continue(p.kept.History, labels, p.stamps); err != nil {
			return p, err
		}
	case opts.Keep:
		p.Rerun = "--keep needs a live instance"
	case opts.Fresh:
		p.Rerun = "--fresh asked for a live run"
	case opts.ForceLive != "":
		p.Rerun = opts.ForceLive
	default:
		if p.entries, p.Rerun, p.Unreadable = ledger.At(LedgerDir(project)).Reuse(labels, claims, p.stamps); p.Rerun != "" {
			p.entries = nil
		}
	}
	for i, label := range labels {
		s := Skip{Step: label}
		if i < len(p.entries) {
			s.Skipped, s.ReliesOn = true, p.entries[i].Run
		}
		p.Skip = append(p.Skip, s)
	}
	return p, nil
}

// Kept loads a run whose instance is still alive, so another run may continue it.
func Kept(project dictionary.Project, id string) (*Record, error) {
	record, dir, release, err := hold(project, id, shared)
	if err != nil {
		return nil, err
	}
	release()
	dir.close()
	switch {
	case record.Cleanup == "continued":
		return nil, fmt.Errorf("%s was continued by %s; continue that run instead", id, record.ContinuedBy)
	case record.Cleanup != "kept":
		return nil, fmt.Errorf("%s kept no instance (cleanup=%s); run with --keep first", id, record.Cleanup)
	case record.Instance == nil:
		return nil, fmt.Errorf("%s never launched an instance", id)
	case len(record.History) < len(live(record.Words)):
		return nil, fmt.Errorf("%s records no history of what drove its instance; run without --continue", id)
	}
	if ok, err := dictionary.Executable(project.Frame("refresh")); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("missing executable frame step %s; --continue needs it", project.Frame("refresh"))
	}
	return &record, nil
}

// Held is a recorded run locked for this process through the directory handle opened once by Claim.
type Held struct {
	Record  Record
	dir     *dirFD
	release func()
}

// Release drops the lock and closes the run directory handle.
func (h *Held) Release() {
	if h == nil {
		return
	}
	if h.release != nil {
		h.release()
		h.release = nil
	}
	if h.dir != nil {
		h.dir.close()
		h.dir = nil
	}
}

// Cleanup tears down the instance the held run kept or left behind through its opened handle.
// A kept run's passes enter the ledger only here, and only when tearing the instance down leaves
// the run's verdict standing.
func (h *Held) Cleanup(project dictionary.Project) error {
	return cleanupAndRecord(project, &h.Record, h.dir)
}

// Claim takes hold of a recorded run, so that this process alone may act on its instance: tear
// it down or take it over. It refuses while the run's own process lives, and while another
// command tears its instance down. A run whose process died holds nothing, so its instance can
// still be torn down. Call Release to let go.
func Claim(project dictionary.Project, id string) (*Held, error) {
	record, dir, release, err := hold(project, id, exclusive)
	if err != nil {
		return nil, err
	}
	return &Held{Record: record, dir: dir, release: release}, nil
}

// Running reports whether a recorded run's process still lives.
func Running(project dictionary.Project, id string) bool {
	if !validName(id) {
		return false
	}
	runsDir, err := openDir(RunsDir(project))
	if err != nil {
		return false
	}
	defer runsDir.close()
	runDir, err := runsDir.openSubdir(id)
	if err != nil {
		return false
	}
	defer runDir.close()
	return lockedIn(runDir, "run.lock")
}

// holdWait is how long a command waits for another that holds a finished run only briefly:
// one reading it, or one taking its instance over.
const holdWait = 500 * time.Millisecond

// hold opens a recorded run's directory without following links, locks it in mode and reads its
// record under the lock. A run that is still going is refused at once; another holder is waited
// for up to holdWait, so commands that only read a run never refuse one another.
func hold(project dictionary.Project, id string, mode int) (record Record, runDir *dirFD, release func(), err error) {
	if !validName(id) {
		return record, nil, nil, fmt.Errorf("%s is not a run of %s", id, project.Name)
	}
	runsDir, err := openDir(RunsDir(project))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return record, nil, nil, fmt.Errorf("%s is not a run of %s", id, project.Name)
		}
		return record, nil, nil, err
	}
	runDir, err = runsDir.openSubdir(id)
	if errors.Is(err, errLink) {
		// A process outside the run replaced the run directory with a link after the run ended.
		// Reading a record through it could name another instance, so verilex refuses, and says how
		// to get the instance torn down.
		if st, lstatErr := runsDir.lstat(id); lstatErr == nil && uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
			runsDir.close()
			return record, nil, nil, fmt.Errorf("%s: run directory %s is a link, and verilex does not follow it; move the real directory back to tear its instance down", id, filepath.Join(runsDir.path, id))
		}
	}
	runsDir.close()
	if err != nil || !runDir.hasRegularFile("run.json") {
		runDir.close()
		return record, nil, nil, fmt.Errorf("%s is not a run of %s", id, project.Name)
	}
	for deadline := time.Now().Add(holdWait); ; time.Sleep(10 * time.Millisecond) {
		release, err = tryLockIn(runDir, "run.lock", mode)
		if !errors.Is(err, errBusy) {
			break
		}
		if current, readErr := readRecordIn(runDir, "run.json"); readErr == nil && current.Cleanup == "pending" {
			runDir.close()
			return record, nil, nil, fmt.Errorf("%s is still running and owns its instance; wait until it finishes", id)
		}
		if time.Now().After(deadline) {
			runDir.close()
			return record, nil, nil, fmt.Errorf("%s's instance is in use by another verilex command; try again once it finishes", id)
		}
	}
	if err != nil {
		runDir.close()
		return record, nil, nil, err
	}
	if record, err = readRecordIn(runDir, "run.json"); err != nil {
		release()
		runDir.close()
		return record, nil, nil, err
	}
	return record, runDir, release, nil
}

// live returns the words a run drove itself, leaving out results it reused.
func live(words []WordRecord) []WordRecord {
	result := []WordRecord{}
	for _, word := range words {
		if word.ReliesOn == "" {
			result = append(result, word)
		}
	}
	return result
}
