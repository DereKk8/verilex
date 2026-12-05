// Package runner owns the trust frame, the run record, and when a chain runs live or is skipped.
package runner

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/ledger"
	"github.com/DereKk8/verilex/internal/stamp"
	"github.com/DereKk8/verilex/internal/verdict"
	"github.com/dlclark/regexp2"
)

const frameTimeout = 1800

type Run struct {
	project  dictionary.Project
	steps    []dictionary.Step
	patterns []*regexp2.Regexp
	record   Record
	// keep is set when the instance outlives the run, which is when its history is recorded.
	keep bool
	// release lets go of the lock the run holds for as long as it lives (see Claim).
	release func()
	// env changes the environment of every frame step and word; trial keeps the run out of the
	// ledger. Only Trial sets them.
	env   Env
	trial bool
}

// Env changes the environment a run's frame steps and words see: Set adds or overrides
// variables and Unset removes them. Onboarding plants defects through it.
type Env struct {
	Set   map[string]string
	Unset []string
}

// New records a run under an id no other run of the project holds and keeps hold of it until
// Execute returns: while it lives, no other verilex process may tear down or take over its instance.
func New(project dictionary.Project, chain string, steps []dictionary.Step) (*Run, error) {
	return newRun(project, chain, steps, "")
}

// Snapshot returns the run record before execution so callers can record its start.
func (r *Run) Snapshot() Record { return r.record }

// Trial runs a chain live on a fresh instance outside the product's run history: its record and
// evidence go to dir, env applies to every frame step and word, and nothing it proves enters the
// ledger or counts as a use. Onboarding drives its trials through it.
func Trial(project dictionary.Project, chain string, steps []dictionary.Step, dir string, env Env) (Record, error) {
	r, err := newRun(project, chain, steps, dir)
	if err != nil {
		return Record{}, err
	}
	r.env, r.trial = env, true
	return r.Execute(Plan{Rerun: "onboarding trial", stamps: make([]stamp.Stamp, len(steps))}, Options{})
}

// newRun records a run under a fresh id, in the project's run history, or in dir when one is given.
func newRun(project dictionary.Project, chain string, steps []dictionary.Step, dir string) (*Run, error) {
	patterns, err := patterns(project)
	if err != nil {
		return nil, err
	}
	var id string
	if dir == "" {
		id, dir, err = reserve(RunsDir(project))
	} else {
		id, err = trialID(dir)
	}
	if err != nil {
		return nil, err
	}
	release, err := tryLock(filepath.Join(dir, "run.lock"), exclusive)
	if err != nil {
		return nil, err
	}
	r := &Run{project: project, steps: steps, patterns: patterns, release: release, record: Record{
		Run: id, Project: project.Name, Root: project.Root, Chain: chain, Steps: len(steps), Dir: dir, Started: now(), Frame: []Frame{}, Words: []WordRecord{}, Cleanup: "pending",
	}}
	if err := r.save(); err != nil {
		release()
		return nil, err
	}
	return r, nil
}

// reserve creates the directory of a new run under an id no other run of the project holds. The
// id labels everything the run launches, so two runs never share one; its random part keeps
// runs recorded under different state homes apart too.
func reserve(runs string) (id, dir string, err error) {
	if err = os.MkdirAll(runs, 0700); err != nil {
		return "", "", err
	}
	for {
		var suffix [6]byte
		if _, err = rand.Read(suffix[:]); err != nil {
			return "", "", err
		}
		id = fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(suffix[:]))
		dir = filepath.Join(runs, id)
		if err = os.Mkdir(dir, 0700); !errors.Is(err, fs.ErrExist) {
			return id, dir, err
		}
	}
}

// trialID creates a trial's own directory and names the trial with a fresh id.
func trialID(dir string) (string, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(suffix[:])), os.MkdirAll(dir, 0700)
}

// Refused stops a run before it starts anything: the run leaves no record behind.
type Refused struct{ Err error }

func (e Refused) Error() string { return e.Err.Error() }
func (e Refused) Unwrap() error { return e.Err }

// Execute carries out a plan made by Decide for this chain. A fully skipped plan on a fresh
// instance launches nothing; otherwise the chain runs inside the trust frame, on a fresh instance
// or on the kept one the plan continues, and the steps the plan skips reuse their proof.
func (r *Run) Execute(p Plan, opts Options) (Record, error) {
	defer r.release()
	defer r.record.removePycache()
	r.record.Rerun, r.record.Ticket, r.keep = p.Rerun, opts.Ticket, opts.Keep
	if p.kept == nil && p.Skipped() {
		return r.reuse(p.entries, p.stamps)
	}
	if p.kept != nil {
		if err := r.handOver(p.kept); err != nil {
			// Nothing ran and nothing was launched, so the run leaves no record.
			os.RemoveAll(r.record.Dir)
			return Record{}, Refused{err}
		}
	}
	base := len(r.record.History)
	err := r.drive(p)
	r.settle(p.stamps, base)
	if err != nil {
		r.stop(verdict.Inconclusive, err.Error())
	}
	// A word that replaced the run directory leaves no record to tear a kept instance down from,
	// so verilex tears it down now and saves nothing through the link.
	_, dirErr := realDirectory(r.record.Dir)
	replaced := dirErr != nil
	if opts.Keep && !replaced {
		r.record.Cleanup = "kept"
	} else if r.record.Instance != nil || p.kept == nil || replaced {
		if cleanErr := cleanup(r.project, &r.record, r.record.Dir, r.env); cleanErr != nil {
			r.record.Verdict = ptr(verdict.Inconclusive)
			r.record.Reason = ptr(cleanErr.Error())
			err = cleanErr
		}
	}
	if replaced {
		if err == nil {
			err = dirErr
		}
		return r.record, err
	}
	proven := map[string]ledger.Entry{}
	if !r.trial {
		proven = r.proven(p.stamps)
	}
	if opts.Keep {
		// Tearing a kept instance down can still turn the run inconclusive, so what it proves
		// waits in the record until `verilex cleanup` ends the run (see Cleanup).
		r.record.Unrecorded, r.record.Ledger, proven = proven, LedgerDir(r.project), nil
	}
	if saveErr := r.save(); saveErr != nil {
		return r.record, saveErr
	}
	// A ledger that misses a result only costs a later re-run, so a failed write never changes the verdict.
	if !r.trial {
		_ = ledger.At(LedgerDir(r.project)).Record(proven)
	}
	return r.record, err
}

// handOver makes this run the owner of a kept instance: from now on only this run may drive or
// tear it down. Claim and the second read under it let exactly one run take over an instance.
func (r *Run) handOver(kept *Record) error {
	current, release, err := Claim(r.project, kept.Run)
	if err != nil {
		return err
	}
	defer release()
	switch {
	case current.Cleanup == "continued":
		return fmt.Errorf("%s was continued by %s; continue that run instead", current.Run, current.ContinuedBy)
	case current.Cleanup != "kept":
		return fmt.Errorf("%s no longer keeps its instance (cleanup=%s)", current.Run, current.Cleanup)
	}
	r.record.Instance, r.record.Owner, r.record.Continues = current.Instance, current.owner(), current.Run
	if r.keep {
		r.record.History = append([]ledger.Entry{}, current.History...)
	}
	if err = r.save(); err != nil {
		return err
	}
	current.Cleanup, current.ContinuedBy = "continued", r.record.Run
	return Save(current.Dir, &current)
}

// reuse records a run that relies on earlier green results instead of launching anything.
func (r *Run) reuse(entries []ledger.Entry, stamps []stamp.Stamp) (Record, error) {
	for i := range r.steps {
		r.record.Words = append(r.record.Words, r.reused(i, entries[i], stamps[i]))
	}
	r.record.Skipped = true
	r.record.Verdict = ptr(verdict.Green)
	r.record.Cleanup = "none"
	r.record.EvidenceKept = ptr(true)
	r.record.Finished = now()
	return r.record, r.save()
}

func (r *Run) reused(i int, entry ledger.Entry, s stamp.Stamp) WordRecord {
	step := r.steps[i]
	return WordRecord{
		Word: step.Word.Name, Args: step.Argv, Provides: step.Provides, Implements: step.Word.Implements, Proves: step.Word.Proves(), Entry: step.Word.Entry,
		Verdict: verdict.Green, Observation: entry.Observation, Evidence: entry.Evidence,
		Stamp: s.Digest, ReliesOn: entry.Run,
	}
}

// proven returns the ledger entries for this run's green steps. A run that ended inconclusive
// proves nothing, and a step whose stamp changed while the run was going is not recorded. A run
// on a continued instance proves nothing for a fresh one: that instance's history is not what
// the stamps claim, so its results stand only in the instance's own history.
func (r *Run) proven(before []stamp.Stamp) map[string]ledger.Entry {
	entries := map[string]ledger.Entry{}
	if r.record.Verdict == nil || *r.record.Verdict == verdict.Inconclusive || r.record.Continues != "" {
		return entries
	}
	after := stamp.Chain(r.project, r.steps)
	for i, word := range r.record.Words {
		if word.Verdict != verdict.Green || word.ReliesOn != "" || before[i].Digest == "" || before[i].Digest != after[i].Digest {
			continue
		}
		entries[before[i].Slot] = r.entry(i, word, before[i])
	}
	return entries
}

// settle drops the proof of every history entry this run added whose stamp changed while the
// run was going, for example because refresh rewrote an input: the instance holds its effects,
// but nothing may rely on them, so a later --continue that needs the word again refuses.
func (r *Run) settle(before []stamp.Stamp, base int) {
	if len(r.record.History) == base {
		return
	}
	after := stamp.Chain(r.project, r.steps)
	for k := base; k < len(r.record.History); k++ {
		for i, s := range before {
			if s.Slot == r.record.History[k].Slot && s.Digest != after[i].Digest {
				r.record.History[k].Stamp = ""
			}
		}
	}
}

func (r *Run) entry(i int, word WordRecord, s stamp.Stamp) ledger.Entry {
	return ledger.Entry{
		Label: r.steps[i].Label(), Verdict: word.Verdict, Stamp: s.Digest, Components: s.Components, Claim: r.steps[i].Word.Proves(),
		Run: r.record.Run, Owner: r.record.owner(), Evidence: word.Evidence, Observation: word.Observation, Recorded: now(),
	}
}

func (r *Run) drive(p Plan) error {
	if p.kept != nil {
		return r.resume(p)
	}
	frame, err := r.frame("launch", "launch")
	if err != nil {
		return err
	}
	if frame.Exit == nil || *frame.Exit != 0 {
		r.stop(verdict.Inconclusive, "launch exited "+exitText(frame.Exit))
		return nil
	}
	data, err := readStdout(frame.Evidence)
	if err != nil {
		return err
	}
	var launched map[string]any
	if json.Unmarshal(data, &launched) != nil {
		r.stop(verdict.Inconclusive, "launch printed no JSON object with an 'instance'")
		return nil
	}
	instance, ok := launched["instance"]
	if !ok {
		r.stop(verdict.Inconclusive, "launch printed no JSON object with an 'instance'")
		return nil
	}
	// A secret only a decoded value shows, such as a project pattern anchored to a whole value,
	// ends the launch as a scanned one does: the instance is not recorded, and cleanup finds it by
	// the run's label.
	_, hidden, err := redactValue(launched, r.patterns)
	if err != nil {
		return err
	}
	if hidden {
		if err = replaceWhole(filepath.Join(frame.Evidence, "stdout")); err != nil {
			return err
		}
		last := &r.record.Frame[len(r.record.Frame)-1]
		last.Leak, last.Exit = "stdout", ptr(2)
		r.stop(verdict.Inconclusive, "launch exited 2")
		return r.save()
	}
	r.record.Instance = instance
	if r.keep {
		r.record.History = []ledger.Entry{}
	}
	if err = r.save(); err != nil {
		return err
	}
	return r.words(p)
}

// resume refreshes a kept instance up to the current checkout, keeping its states, before the
// doctor vouches for it again.
func (r *Run) resume(p Plan) error {
	frame, err := r.frame("refresh", "refresh")
	if err != nil {
		return err
	}
	if frame.Exit == nil || *frame.Exit != 0 {
		r.stop(verdict.Inconclusive, "refresh exited "+exitText(frame.Exit))
		return nil
	}
	return r.words(p)
}

// words runs the chain on the instance, after the doctor vouches for it. The plan's skipped
// steps come first: they reuse proof the instance or the ledger already holds.
func (r *Run) words(p Plan) error {
	stamps := p.stamps
	healthy, err := r.doctor("doctor")
	if err != nil || !healthy {
		return err
	}
	available := map[string]bool{}
	for index, step := range r.steps {
		if index < len(p.entries) {
			r.record.Words = append(r.record.Words, r.reused(index, p.entries[index], stamps[index]))
			for _, state := range step.Provides {
				available[state] = true
			}
			continue
		}
		states := make([]string, 0, len(available))
		for s := range available {
			states = append(states, s)
		}
		sort.Strings(states)
		entry, err := r.word(index+1, step, states)
		if err != nil {
			return err
		}
		entry.Stamp = stamps[index].Digest
		r.record.Words = append(r.record.Words, entry)
		if r.record.History != nil {
			applied := r.entry(index, entry, stamps[index])
			applied.Slot, applied.ReadOnly = stamps[index].Slot, step.Word.ReadOnly
			r.record.History = append(r.record.History, applied)
		}
		if err = r.save(); err != nil {
			return err
		}
		if entry.Verdict != verdict.Green {
			reason := step.Label()
			if dictionary.Truthy(entry.Reason) {
				reason += ": " + fmt.Sprint(entry.Reason)
			}
			r.stop(entry.Verdict, reason)
			_, err = r.doctor("doctor-after-failure")
			return err
		}
		for _, state := range step.Provides {
			available[state] = true
		}
	}
	r.record.Verdict = ptr(verdict.Green)
	return nil
}

func (r *Run) word(index int, step dictionary.Step, states []string) (WordRecord, error) {
	evidence := filepath.Join(r.record.Dir, fmt.Sprintf("%02d-%s", index, step.Word.Name))
	args := map[string]string{}
	for i, arg := range step.Word.Args {
		args[arg] = step.Argv[i]
	}
	state := struct {
		Run      string            `json:"run"`
		Instance any               `json:"instance"`
		States   []string          `json:"states"`
		Args     map[string]string `json:"args"`
		Evidence string            `json:"evidence"`
	}{r.record.owner(), r.record.Instance, states, args, evidence}
	stdin, err := json.Marshal(state)
	if err != nil {
		return WordRecord{}, err
	}
	started := time.Now()
	code, err := execute(append([]string{step.Word.Run()}, step.Argv...), evidence, environment(r.project, &r.record, evidence, r.env), step.Word.Timeout, string(stdin), true)
	lingering := errors.Is(err, errLeftover)
	if err != nil && !lingering {
		return WordRecord{}, err
	}
	// The report is judged as the word wrote it, because redacting two secret keys alike would
	// drop a value; redactJudgment keeps every secret out of what is recorded.
	var written, stdout []byte
	if code != nil {
		if written, err = readStdout(evidence); err != nil && !errors.Is(err, fs.ErrPermission) {
			return WordRecord{}, err
		}
	}
	judged := verdict.Judge(code, written, step.Word.Timeout)
	found, err := scan(evidence, r.patterns, nil)
	if err != nil {
		return WordRecord{}, err
	}
	if code != nil {
		if stdout, err = readStdout(evidence); err != nil && !errors.Is(err, fs.ErrPermission) {
			return WordRecord{}, err
		}
	}
	hidden, err := redactJudgment(&judged, stdout, evidence, r.patterns)
	if err != nil {
		return WordRecord{}, err
	}
	if hidden && found.Leak == "" {
		found.Leak = "stdout"
	}
	if lingering {
		judged.Verdict = verdict.Inconclusive
		judged.Reason = errLeftover.Error()
	}
	if cause := found.Cause(); cause != "" {
		judged.Verdict = verdict.Inconclusive
		judged.Reason = cause
	}
	return WordRecord{lingered: lingering, Word: step.Word.Name, Args: step.Argv, Provides: step.Provides, Implements: step.Word.Implements, Proves: step.Word.Proves(), Entry: step.Word.Entry, Verdict: judged.Verdict, Reported: judged.Reported, Reason: judged.Reason, Observation: judged.Observation, Detail: judged.Detail, Exit: code, Seconds: math.RoundToEven(time.Since(started).Seconds()*100) / 100, Evidence: evidence}, nil
}

// readStdout refuses links from the run directory down to stdout; the scan names the refusal.
func readStdout(evidence string) ([]byte, error) {
	if _, err := inEvidence(evidence, "stdout"); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(evidence, "stdout"))
}

func (r *Run) frame(step, label string) (Frame, error) {
	evidence := filepath.Join(r.record.Dir, "frame-"+label)
	code, err := execute([]string{r.project.Frame(step)}, evidence, environment(r.project, &r.record, evidence, r.env), frameTimeout, "", false)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{Step: label, Exit: code, Evidence: evidence}
	f.Scan, err = scan(evidence, r.patterns, nil)
	if err != nil {
		return f, err
	}
	if f.Cause() != "" && f.Exit != nil && *f.Exit == 0 {
		f.Exit = ptr(2)
	}
	r.record.Frame = append(r.record.Frame, f)
	return f, r.save()
}

func (r *Run) doctor(label string) (bool, error) {
	f, err := r.frame("doctor", label)
	if err != nil {
		return false, err
	}
	if f.Exit == nil || *f.Exit != 0 {
		r.stop(verdict.Inconclusive, label+" refused the instance (exit "+exitText(f.Exit)+")")
		return false, nil
	}
	return true, nil
}

func (r *Run) stop(v verdict.Verdict, reason string) {
	if verdict.Overrides(r.record.Verdict, v) {
		r.record.Verdict = ptr(v)
		r.record.Reason = ptr(reason)
	}
}

func (r *Run) save() error { return Save(r.record.Dir, &r.record) }

// Cleanup tears down the instance a run kept or left behind. A kept run's passes enter the ledger
// only here, and only when tearing the instance down leaves the run's verdict standing.
func Cleanup(project dictionary.Project, record *Record, dir string) error {
	if err := cleanup(project, record, dir, Env{}); err != nil {
		return err
	}
	proven := record.Unrecorded
	if len(proven) == 0 {
		return nil
	}
	record.Unrecorded = nil
	if err := Save(dir, record); err != nil {
		return err
	}
	if record.Verdict != nil && *record.Verdict != verdict.Inconclusive {
		// As at the end of a run, a ledger that misses a result only costs a later re-run.
		// A record kept before runs named their ledger falls back to cleanup's own.
		dir := record.Ledger
		if dir == "" {
			dir = LedgerDir(project)
		}
		_ = ledger.At(dir).Record(proven)
	}
	return nil
}

func cleanup(project dictionary.Project, record *Record, dir string, env Env) error {
	defer record.removePycache()
	evidence := filepath.Join(dir, "frame-cleanup")
	// A word may have replaced the run directory, or planted a link or other entry where the
	// cleanup frame step writes: frame-cleanup, its records or the Python cache. The instance must
	// still be torn down, so the step then writes its evidence and its Python bytecode to a new
	// private folder instead, never through what the word planted.
	_, dirErr := realDirectory(dir)
	earlier, err := startCleanup(record, dir, evidence)
	if err != nil {
		return err
	}
	if earlier {
		// An earlier attempt's teardown may have printed a secret that attempt never scanned;
		// this teardown rewrites the evidence, so hold the leak first.
		p, err := patterns(project)
		if err != nil {
			return err
		}
		prior, err := scan(evidence, p, holdLeak(record, dir, record.Run, "cleanup", Scan{}))
		if err != nil {
			return err
		}
		// A verilex from before leaks were held redacted a teardown's leak and, when its cleanup
		// failed, saved it nowhere: only the marker it left shows the leak.
		if prior.Cause() == "" && !slices.ContainsFunc(record.Held, func(h HeldLeak) bool { return h.Run == record.Run && h.Step == "cleanup" }) {
			prior.Leak = markedEntry(evidence)
		}
		// Evidence verilex cannot read is a cause too, and this teardown may remove it.
		if err := holdCause(record, dir, record.Run, "cleanup", prior, Scan{}); err != nil {
			return err
		}
	}
	blocked := ""
	switch {
	case dirErr != nil:
	case !writable(evidence, "stdout", "stderr", "exit"):
		blocked = "frame-cleanup"
	case !writable(record.pycache()):
		blocked = "pycache"
	}
	moved := ""
	if dirErr != nil || blocked != "" {
		if moved, err = os.MkdirTemp(filepath.Dir(dir), record.Run+".cleanup-*"); err != nil {
			return err
		}
		evidence = filepath.Join(moved, "frame-cleanup")
	}
	step := record
	if moved != "" {
		copied := *record
		copied.Dir = moved
		step = &copied
		defer os.RemoveAll(copied.pycache())
	}
	code, err := execute([]string{project.Frame("cleanup")}, evidence, environment(project, step, evidence, env), frameTimeout, "", false)
	if err != nil {
		return err
	}
	// The instance is torn down, so nothing the run's frame steps and words started may run on:
	// each of them carries the run's VERILEX_RUN. A process launch left behind may have written
	// into a frame step's evidence after verilex scanned it, so each is scanned again once none
	// runs.
	lingering := stopLeftovers(0, 0, "VERILEX_RUN="+record.owner())
	if lingering != nil && !errors.Is(lingering, errLeftover) {
		return lingering
	}
	f := Frame{Step: "cleanup", Exit: code, Evidence: evidence}
	p, err := patterns(project)
	if err != nil {
		return err
	}
	late, err := rescanFrames(record, dir, p, earlier)
	if err != nil {
		return err
	}
	f.Scan, err = scan(evidence, p, holdLeak(record, dir, record.Run, "cleanup", Scan{}))
	if err != nil {
		return err
	}
	if f.Cause() == "" {
		for _, h := range record.Held {
			if h.Run == record.Run && h.Step == "cleanup" && h.Cause() != "" {
				f.Scan = h.Scan
				break
			}
		}
	}
	if f.Cause() != "" && code != nil && *code == 0 {
		f.Exit = ptr(2)
	}
	record.Frame = append(record.Frame, f)
	record.Cleanup = "failed"
	if code != nil && *code == 0 {
		record.Cleanup = "done"
	}
	kept := true
	for _, word := range live(record.Words) {
		info, err := inEvidence(word.Evidence, "stdout")
		if err != nil || info.IsDir() {
			kept = false
		}
	}
	record.EvidenceKept = &kept
	if (code == nil || *code != 0) && (record.Verdict == nil || *record.Verdict == verdict.Green) {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr("cleanup exited " + exitText(code) + "; the instance may outlive the run")
	}
	if !kept {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr("evidence did not survive cleanup")
	}
	if lingering != nil {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr("a process the run started did not stop")
	}
	if late != "" {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr(late)
	}
	if cause := f.Cause(); cause != "" {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr(cause)
	}
	record.Finished = now()
	if dirErr != nil {
		reason := "run directory was replaced by a link; cleanup evidence in " + moved
		record.Verdict, record.Reason = ptr(verdict.Inconclusive), ptr(reason)
		return errors.New(reason)
	}
	if blocked != "" {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr(blocked + " was replaced by a link; cleanup evidence in " + moved)
	}
	return Save(dir, record)
}

// writable reports whether a directory verilex writes into, and the named records in it, are
// absent or verilex's own: a real directory holding regular files, never a link or other entry.
func writable(dir string, names ...string) bool {
	if _, err := realDirectory(dir); err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	for _, name := range names {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// rescanFrames scans again the evidence of every frame step that ran on the record's instance:
// the record's own and those of the kept runs it continues, back to the launch. It records each
// cause on its frame step: in the record, or saved in the kept run's own record. It returns the
// first cause this scan found, or, when it found none, the first one an earlier cleanup found. A leak an interrupted cleanup held is restored to
// its frame step, because that cleanup may have redacted the secret before it saved the frame's
// record. A cause a cleanup by an older verilex saved on a kept run's frame step counts as found
// too, for the same reason, and is held before the next frame step is scanned. A run fails every
// frame step it finds a cause on, so a cause on a passing frame step is always a cleanup's. On a
// failed frame step it may be one the kept run found while it ran and reported, so it counts only
// when a cleanup ran on a run after that kept run without knowing it, or the frame step's evidence
// changed since (see startCleanup).
func rescanFrames(record *Record, dir string, patterns []*regexp2.Regexp, earlier bool) (string, error) {
	type frameKey struct{ run, step string }
	held := map[frameKey]HeldLeak{}
	addHeld := func(items []HeldLeak) {
		for _, h := range items {
			if k := (frameKey{h.Run, h.Step}); h.Cause() != "" && held[k].Cause() == "" {
				held[k] = h
			}
		}
	}
	addHeld(record.Held)
	// cleaned lists, for each run from this one back that a cleanup ran on, the causes on failed
	// frame steps that were there before it; nil when any cause may be that cleanup's.
	cleaned := [][]HeldLeak{}
	unknown := func(run, step string, s Scan, evidence string) bool {
		if len(cleaned) == 0 {
			return false
		}
		digest := evidenceDigest(evidence)
		for _, known := range cleaned {
			if !slices.ContainsFunc(known, func(h HeldLeak) bool {
				return h.Run == run && h.Step == step && h.Scan == s && h.Digest != "" && h.Digest == digest
			}) {
				return true
			}
		}
		return false
	}
	// earlier: a cleanup ran on this run before this one, and knew only record.Known.
	if earlier {
		cleaned = append(cleaned, record.Known)
	}

	first, fresh := "", ""
	check := func(run string, frames []Frame, kept bool) (bool, error) {
		changed := false
		for i := range frames {
			stored := frames[i].Scan
			passed := frames[i].Exit != nil && *frames[i].Exit == 0
			// The newer of a cause an earlier cleanup saved on a kept frame step and the leak an
			// interrupted cleanup held: the held leak when the record still holds what it held
			// over, else the saved cause. It is held before the scan, which can fail.
			var earlierCause Scan
			h, ok := held[frameKey{run, frames[i].Step}]
			if kept && stored.Cause() != "" && (passed || unknown(run, frames[i].Step, stored, frames[i].Evidence)) {
				earlierCause = stored
			}
			if ok && (earlierCause.Cause() == "" || h.Over != nil && *h.Over == stored) {
				earlierCause = h.Scan
			}
			// A verilex from before leaks were held redacted a late leak and, when its cleanup
			// failed, saved it nowhere: on a frame step with no cause, only its marker shows it.
			if earlierCause.Cause() == "" && stored.Cause() == "" && len(cleaned) > 0 {
				earlierCause.Leak = markedEntry(frames[i].Evidence)
			}
			if earlierCause.Cause() != "" {
				if err := holdCause(record, dir, run, frames[i].Step, earlierCause, stored); err != nil {
					return false, err
				}
			}
			found, err := scan(frames[i].Evidence, patterns, holdLeak(record, dir, run, frames[i].Step, stored))
			if err != nil {
				return false, err
			}
			if found.Cause() != "" {
				if fresh == "" {
					fresh = found.Cause()
				}
			} else {
				found = earlierCause
			}
			if found.Cause() == "" {
				continue
			}
			if err := holdCause(record, dir, run, frames[i].Step, found, stored); err != nil {
				return false, err
			}
			changed = changed || found != stored
			frames[i].Scan = found
			if first == "" {
				first = found.Cause()
			}
		}
		return changed, nil
	}
	if _, err := check(record.Run, record.Frame, false); err != nil {
		return "", err
	}
	for previous := record.Continues; previous != ""; {
		earlierDir := filepath.Join(filepath.Dir(dir), previous)
		earlier, err := ReadRecord(filepath.Join(earlierDir, "run.json"))
		if err != nil {
			return "", err
		}
		// A cleanup of a kept run that was interrupted held its leak on that run; a run that
		// continued it then inherited the leak.
		addHeld(earlier.Held)
		if earlier.Late != "" {
			if first == "" {
				first = earlier.Late
			}
			if err := holdLate(record, dir, earlier.Late); err != nil {
				return "", err
			}
		}
		changed, err := check(earlier.Run, earlier.Frame, true)
		if err != nil {
			return "", err
		}
		if changed {
			if err = Save(earlierDir, &earlier); err != nil {
				return "", err
			}
		}
		if teardown := filepath.Join(earlierDir, "frame-cleanup"); pathPresent(teardown) {
			cleaned = append(cleaned, earlier.Known)
			// A cleanup of the kept run that failed after its teardown saved no cleanup frame
			// step, so nothing scanned that teardown's evidence: scan it as that run's.
			if !slices.ContainsFunc(earlier.Frame, func(f Frame) bool { return f.Step == "cleanup" }) {
				if _, err := check(earlier.Run, []Frame{{Step: "cleanup", Evidence: teardown}}, true); err != nil {
					return "", err
				}
			}
		}
		previous = earlier.Continues
	}
	if fresh != "" {
		return fresh, nil
	}
	return first, nil
}

// startCleanup reports whether a cleanup ran on the record before this one. When none did, it
// saves on the record, before cleanup creates its frame-cleanup directory, the causes the kept runs
// it continues hold on failed frame steps (those the kept runs found while they ran), each with a
// digest of the step's evidence. A retry of this cleanup then counts as late another cause there,
// or the same cause in evidence that changed, such as a secret an older verilex's cleanup redacted.
// A kept record it cannot read fails the cleanup before teardown, so no attempt runs without it.
func startCleanup(record *Record, dir, evidence string) (bool, error) {
	if pathPresent(evidence) {
		return true, nil
	}
	known := []HeldLeak{}
	for previous := record.Continues; previous != ""; {
		earlier, err := ReadRecord(filepath.Join(filepath.Dir(dir), previous, "run.json"))
		if err != nil {
			return false, err
		}
		for _, f := range earlier.Frame {
			if f.Cause() != "" && (f.Exit == nil || *f.Exit != 0) {
				known = append(known, HeldLeak{Run: earlier.Run, Step: f.Step, Scan: f.Scan, Digest: evidenceDigest(f.Evidence)})
			}
		}
		previous = earlier.Continues
	}
	if len(known) == 0 || slices.Equal(known, record.Known) {
		return false, nil
	}
	record.Known = known
	if _, err := realDirectory(dir); err != nil {
		// A word replaced the run directory: no record can be saved, and none is left to retry.
		return false, nil
	}
	return false, Save(dir, record)
}

// pathPresent reports whether path already exists (or cannot be confirmed absent).
func pathPresent(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// holdLeak saves, before cleanup redacts a leak it finds in frame evidence, the record cleanup ends
// as inconclusive with that leak and the frame step that held it. A cleanup killed or failed after
// the redaction no longer finds the secret when it is retried, so the leak and its frame must
// already be on the record.
func holdLeak(record *Record, dir, run, step string, over Scan) func(Scan) error {
	return func(found Scan) error {
		return holdCause(record, dir, run, step, found, over)
	}
}

// holdCause holds found as the leak of the run's frame step, over the cause that frame step's
// record holds now.
func holdCause(record *Record, dir, run, step string, found, over Scan) error {
	cause := found.Cause()
	if cause == "" {
		return nil
	}
	changed := false
	if record.Late == "" {
		record.Late = cause
		record.Verdict, record.Reason = ptr(verdict.Inconclusive), ptr(record.Late)
		changed = true
	}
	if run != "" && step != "" {
		idx := slices.IndexFunc(record.Held, func(h HeldLeak) bool { return h.Run == run && h.Step == step })
		if idx < 0 {
			record.Held = append(record.Held, HeldLeak{Run: run, Step: step, Scan: found, Over: &over})
			changed = true
		} else if h := &record.Held[idx]; h.Scan != found || h.Over == nil || *h.Over != over {
			h.Scan, h.Over = found, &over
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if _, err := realDirectory(dir); err != nil {
		// A word replaced the run directory: no record can be saved, and none is left to retry.
		return nil
	}
	return Save(dir, record)
}

func holdLate(record *Record, dir, cause string) error {
	if cause == "" || record.Late != "" {
		return nil
	}
	record.Late = cause
	record.Verdict, record.Reason = ptr(verdict.Inconclusive), ptr(record.Late)
	return Save(dir, record)
}

// environment is what a frame step or word runs with. Python keeps its bytecode in the run's own
// directory, never beside the code: neither drift nor a stamp reads interpreter caches, so a
// cache in the checkout must never run in place of the code they fingerprint. A fresh directory
// per run also never holds bytecode a same-second edit left stale.
func environment(project dictionary.Project, record *Record, evidence string, change Env) []string {
	instance, _ := json.Marshal(record.Instance)
	values := map[string]string{"VERILEX_RUN": record.owner(), "VERILEX_PROJECT_ROOT": project.Root, "VERILEX_INSTANCE": string(instance), "VERILEX_EVIDENCE": evidence, "PYTHONPYCACHEPREFIX": record.pycache()}
	env := []string{}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		if _, ok := values[key]; !ok && !slices.Contains(change.Unset, key) {
			if _, ok = change.Set[key]; !ok {
				env = append(env, v)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(change.Set)) {
		env = append(env, key+"="+change.Set[key])
	}
	for _, key := range []string{"VERILEX_RUN", "VERILEX_PROJECT_ROOT", "VERILEX_INSTANCE", "VERILEX_EVIDENCE", "PYTHONPYCACHEPREFIX"} {
		env = append(env, key+"="+values[key])
	}
	return env
}

// pycache is where Python keeps the bytecode of a run's frame steps and words.
func (r Record) pycache() string { return filepath.Join(r.Dir, "pycache") }

func (r Record) removePycache() {
	if _, err := realDirectory(r.Dir); err == nil {
		os.RemoveAll(r.pycache())
	}
}

// owner is the run that launched a record's instance; frame steps and words see it as VERILEX_RUN.
func (r Record) owner() string {
	if r.Owner != "" {
		return r.Owner
	}
	return r.Run
}

func exitText(code *int) string {
	if code == nil {
		return "None"
	}
	return fmt.Sprint(*code)
}

// evidenceDigest is a digest of the names, link targets and contents in a frame step's evidence,
// or "" when it cannot be read whole.
func evidenceDigest(dir string) string {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintf(h, "%q %v\n", rel, entry.Type())
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q\n", target)
		case entry.Type().IsRegular():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			// A redaction can restore the bytes a late write replaced, but it rewrites the file.
			fmt.Fprintf(h, "%d %d\n", info.Size(), info.ModTime().UnixNano())
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()
			if _, err = io.Copy(h, file); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// markedEntry names the first entry under dir whose name or content holds the redaction marker,
// or "" when none does or dir cannot be read.
func markedEntry(dir string) string {
	found := ""
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if path != dir && strings.Contains(entry.Name(), redacted) {
			found = entry.Name()
			return nil
		}
		if entry.Type().IsRegular() && fileHolds(path, redacted) {
			found = entry.Name()
		}
		return nil
	})
	return found
}

// fileHolds reports whether the file at path holds text, reading it in bounded chunks.
func fileHolds(path, text string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	buf := make([]byte, 64<<10)
	carry := 0
	for {
		n, err := file.Read(buf[carry:])
		end := carry + n
		if bytes.Contains(buf[:end], []byte(text)) {
			return true
		}
		if err != nil {
			return false
		}
		// Keep the tail that could start the text across the next read.
		carry = min(len(text)-1, end)
		copy(buf, buf[end-carry:end])
	}
}
