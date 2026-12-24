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
	"hash"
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
	"golang.org/x/sys/unix"
)

const frameTimeout = 1800

type Run struct {
	project  dictionary.Project
	steps    []dictionary.Step
	patterns secrets
	record   Record
	// dir is the run directory handle opened once at run creation and kept until Execute returns.
	dir *dirFD
	// stepIDs maps each step's evidence directory name to the inode opened before that step ran.
	stepIDs map[string]dirID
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
	var runDir *dirFD
	if dir == "" {
		id, runDir, err = reserve(RunsDir(project))
	} else {
		id, runDir, err = openTrialDir(dir)
	}
	if err != nil {
		return nil, err
	}
	release, err := tryLockIn(runDir, "run.lock", exclusive)
	if err != nil {
		runDir.close()
		return nil, err
	}
	r := &Run{project: project, steps: steps, patterns: patterns, dir: runDir, stepIDs: map[string]dirID{}, release: release, record: Record{
		Run: id, Project: project.Name, Root: project.Root, Chain: chain, Steps: len(steps), Dir: runDir.path, Started: now(), Frame: []Frame{}, Words: []WordRecord{}, Cleanup: "pending",
	}}
	if err := r.save(); err != nil {
		r.unlock()
		runDir.close()
		return nil, err
	}
	return r, nil
}

// reserve creates the directory of a new run under an id no other run of the project holds,
// opening every ancestor and the new run directory without following links. The id labels
// everything the run launches, so two runs never share one; its random part keeps runs recorded
// under different state homes apart too.
func reserve(runs string) (id string, runDir *dirFD, err error) {
	runsDir, err := mkdirAllOpen(runs, 0700)
	if err != nil {
		return "", nil, err
	}
	defer runsDir.close()
	for {
		var suffix [6]byte
		if _, err = rand.Read(suffix[:]); err != nil {
			return "", nil, err
		}
		id = fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(suffix[:]))
		runDir, err = runsDir.mkdirNewOpen(id, 0700)
		if !errors.Is(err, fs.ErrExist) {
			return id, runDir, err
		}
	}
}

// openTrialDir creates a trial's own directory without following links and names it with a fresh id.
func openTrialDir(dir string) (string, *dirFD, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", nil, err
	}
	runDir, err := mkdirAllOpen(dir, 0700)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(suffix[:])), runDir, nil
}

func (r *Run) unlock() {
	if r.release != nil {
		r.release()
		r.release = nil
	}
}

// discard removes a refused run's empty directory without following links.
func (r *Run) discard() {
	_ = r.dir.removeContents()
	id, path := r.dir.id, r.dir.path
	r.unlock()
	r.dir.close()
	parent, err := openDir(filepath.Dir(path))
	if err != nil {
		return
	}
	defer parent.close()
	st, err := parent.lstat(filepath.Base(path))
	if err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR || uint64(st.Dev) != id.dev || uint64(st.Ino) != id.ino {
		return
	}
	_ = unlinkatRaw(parent.fd, filepath.Base(path), unix.AT_REMOVEDIR)
}

// Refused stops a run before it starts anything: the run leaves no record behind.
type Refused struct{ Err error }

func (e Refused) Error() string { return e.Err.Error() }
func (e Refused) Unwrap() error { return e.Err }

// Execute carries out a plan made by Decide for this chain. A fully skipped plan on a fresh
// instance launches nothing; otherwise the chain runs inside the trust frame, on a fresh instance
// or on the kept one the plan continues, and the steps the plan skips reuse their proof.
func (r *Run) Execute(p Plan, opts Options) (Record, error) {
	defer r.dir.close()
	defer r.unlock()
	defer func() {
		if r.dir != nil && r.dir.fd >= 0 {
			// A word may have taken the owner's access to the run directory away; give it back,
			// so a later command can still read the record and tear a kept instance down.
			r.dir.restoreOwnerAccess()
			_ = r.dir.removeAll("pycache")
		}
	}()
	r.record.Rerun, r.record.Ticket, r.keep = p.Rerun, opts.Ticket, opts.Keep
	if p.kept == nil && p.Skipped() {
		return r.reuse(p.entries, p.stamps)
	}
	if p.kept != nil {
		if err := r.handOver(p.kept); err != nil {
			// Nothing ran and nothing was launched, so the run leaves no record.
			r.discard()
			return Record{}, Refused{err}
		}
	}
	base := len(r.record.History)
	err := r.drive(p)
	r.settle(p.stamps, base)
	if err != nil {
		r.stop(verdict.Inconclusive, err.Error())
	}
	// A word that replaced the run directory or an ancestor leaves no valid record path to tear a
	// kept instance down from, so verilex tears it down now and saves nothing through the link.
	dirErr := r.dir.verify()
	replaced := dirErr != nil
	if opts.Keep && !replaced {
		r.record.Cleanup = "kept"
	} else if r.record.Instance != nil || p.kept == nil || replaced {
		if cleanErr := cleanupIn(r.project, &r.record, r.dir, r.stepIDs, r.env); cleanErr != nil {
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
	current, keptDir, release, err := hold(r.project, kept.Run, exclusive)
	if err != nil {
		return err
	}
	defer keptDir.close()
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
	return saveIn(keptDir, &current)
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
	frame, launchDir, err := r.runFrame("launch", "launch")
	if err != nil {
		return err
	}
	if frame.Exit == nil || *frame.Exit != 0 {
		launchDir.close()
		r.stop(verdict.Inconclusive, "launch exited "+exitText(frame.Exit))
		return nil
	}
	data, readErr := launchDir.readFileNoFollow("stdout")
	report := data
	if readErr != nil {
		report, _ = readReport(launchDir)
	}
	// A secret only a decoded value shows, such as a project pattern anchored to a whole value,
	// ends the launch as a scanned one does: the instance is not recorded, and cleanup finds it by
	// the run's label.
	last := &r.record.Frame[len(r.record.Frame)-1]
	if err = redactReport(&verdict.Judgment{}, report, launchDir, r.patterns, &last.Scan); err != nil {
		launchDir.close()
		return err
	}
	if last.Cause() != "" {
		launchDir.close()
		last.Exit = ptr(2)
		r.stop(verdict.Inconclusive, "launch exited 2")
		return r.save()
	}
	if readErr != nil {
		launchDir.close()
		return readErr
	}
	var launched map[string]any
	if json.Unmarshal(data, &launched) != nil {
		launchDir.close()
		r.stop(verdict.Inconclusive, "launch printed no JSON object with an 'instance'")
		return nil
	}
	instance, ok := launched["instance"]
	if !ok {
		launchDir.close()
		r.stop(verdict.Inconclusive, "launch printed no JSON object with an 'instance'")
		return nil
	}
	launchDir.close()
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

// wordFault, when set, runs once a word's evidence folder is made, before the word starts. Only the
// test build sets it (faults.go), to change what a concurrent process can change in that window.
var wordFault func(evidence string)

// scannedFault, when set, runs once a word's evidence was scanned, before its report is read again.
// Only the test build sets it (faults.go), to change what a concurrent process can change then.
var scannedFault func(evidence string)

func (r *Run) word(index int, step dictionary.Step, states []string) (WordRecord, error) {
	evName := fmt.Sprintf("%02d-%s", index, step.Word.Name)
	evidence := filepath.Join(r.record.Dir, evName)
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
	evDir, err := r.dir.mkdirOpen(evName, 0700)
	if err != nil {
		if errors.Is(err, errLink) {
			return WordRecord{Word: step.Word.Name, Args: step.Argv, Provides: step.Provides, Implements: step.Word.Implements, Proves: step.Word.Proves(), Entry: step.Word.Entry, Verdict: verdict.Inconclusive, Reason: Scan{Unread: evName}.Cause(), Exit: ptr(2), Seconds: math.RoundToEven(time.Since(started).Seconds()*100) / 100, Evidence: evidence}, nil
		}
		return WordRecord{}, err
	}
	defer evDir.close()
	r.stepIDs[evName] = evDir.id
	if wordFault != nil {
		wordFault(evDir.path)
	}
	code, err := executeOrRefuse(append([]string{step.Word.Run()}, step.Argv...), evDir, environment(r.project, &r.record, evidence, r.record.pycache(), r.env), step.Word.Timeout, string(stdin), true)
	// A word whose evidence folder or records were refused never started: it is inconclusive,
	// and its own folder is the cause, never a stdout it had no chance to write.
	refused := errors.Is(err, errRecordRefused)
	if refused {
		code, err = ptr(2), nil
	}
	// The word may have taken the owner's access to the run directory away; verilex owns it.
	r.dir.restoreOwnerAccess()
	lingering, exitErr := errors.Is(err, errLeftover), err
	if err != nil && !lingering && !errors.Is(err, errExitUnsaved) {
		return WordRecord{}, err
	}
	// The report is judged as the word wrote it, because redacting two secret keys alike would
	// drop a value; redactReport keeps every secret out of what is recorded. If the evidence
	// directory or any ancestor was swapped, stdout is not trusted as the word's report.
	pathOK := evDir.verify() == nil
	var written, report []byte
	var stdoutErr error
	if code != nil && pathOK && !refused {
		// A link, or a log the word closed or removed, is not its report, and neither is one that
		// fails on read; the scan below still runs, so a closed log is repaired, scanned and its
		// siblings' secrets redacted.
		if written, stdoutErr = evDir.readFileNoFollow("stdout"); stdoutErr != nil {
			written = nil
		}
	}
	judged := verdict.Judge(code, written, step.Word.Timeout)
	found, err := scanDir(evDir, r.patterns, nil)
	if err != nil {
		return WordRecord{}, err
	}
	if refused && found.Cause() == "" {
		found.Unread = evName
	}
	if stdoutErr != nil && !errors.Is(stdoutErr, fs.ErrPermission) && !errors.Is(stdoutErr, fs.ErrNotExist) {
		failure, _ := unreadable(unread(stdoutErr))
		found.unreadEntry("stdout", failure)
	}
	if scannedFault != nil {
		scannedFault(evDir.path)
	}
	// A secret that only a decoded value shows also counts in a report verilex could not judge.
	if len(written) > 0 || stdoutErr != nil {
		if report, err = readReport(evDir); err != nil {
			if stdoutErr == nil || !errors.Is(err, fs.ErrPermission) && !errors.Is(err, fs.ErrNotExist) {
				failure, _ := unreadable(unread(err))
				found.unreadEntry("stdout", failure)
			}
			if stdoutErr == nil && !errors.Is(err, errLink) {
				report = written
			}
		}
	}
	if err = redactReport(&judged, report, evDir, r.patterns, &found); err != nil {
		return WordRecord{}, err
	}
	found.exitUnsaved(exitErr, evName)
	if (!pathOK || evDir.verify() != nil) && found.Unread == "" {
		found.Unread = evName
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

func (r *Run) frame(step, label string) (Frame, error) {
	f, evDir, err := r.runFrame(step, label)
	evDir.close()
	return f, err
}

func (r *Run) runFrame(step, label string) (Frame, *dirFD, error) {
	evName := "frame-" + label
	evidence := filepath.Join(r.record.Dir, evName)
	f := Frame{Step: label, Evidence: evidence}
	evDir, err := r.dir.mkdirOpen(evName, 0700)
	if err != nil {
		if errors.Is(err, errLink) {
			f.Exit = ptr(2)
			f.Unread = evName
			r.record.Frame = append(r.record.Frame, f)
			return f, nil, r.save()
		}
		return Frame{}, nil, err
	}
	r.stepIDs[evName] = evDir.id
	code, err := executeIn([]string{r.project.Frame(step)}, evDir, environment(r.project, &r.record, evidence, r.record.pycache(), r.env), frameTimeout, "", false)
	r.dir.restoreOwnerAccess()
	exitErr := err
	if err != nil && !errors.Is(err, errExitUnsaved) {
		evDir.close()
		return Frame{}, nil, err
	}
	f.Exit = code
	f.Scan, err = scanDir(evDir, r.patterns, nil)
	if err != nil {
		evDir.close()
		return f, nil, err
	}
	f.exitUnsaved(exitErr, evName)
	if evDir.verify() != nil && f.Unread == "" {
		f.Unread = evName
	}
	if f.Cause() != "" && f.Exit != nil && *f.Exit == 0 {
		f.Exit = ptr(2)
	}
	r.record.Frame = append(r.record.Frame, f)
	if err = r.save(); err != nil {
		evDir.close()
		return f, nil, err
	}
	return f, evDir, nil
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

func (r *Run) save() error { return saveIn(r.dir, &r.record) }

func cleanupAndRecord(project dictionary.Project, record *Record, runDir *dirFD) error {
	if err := cleanupIn(project, record, runDir, nil, Env{}); err != nil {
		return err
	}
	proven := record.Unrecorded
	if len(proven) == 0 {
		return nil
	}
	record.Unrecorded = nil
	if err := saveIn(runDir, record); err != nil {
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

// cleanupFault, when set, runs once cleanup has opened its own frame-cleanup folder, before the
// teardown starts. Only the test build sets it (faults.go), to plant what a concurrent process can
// plant in that window.
var cleanupFault func(evidence string)

// startCleanupFault, when set, runs as cleanup starts to read the kept runs' records, after it
// checked the run directory. Only the test build sets it (faults.go).
var startCleanupFault func(runDir string)

func cleanupIn(project dictionary.Project, record *Record, runDir *dirFD, stepIDs map[string]dirID, env Env) error {
	defer func() { _ = runDir.removeAll("pycache") }()
	evName := "frame-cleanup"
	evidence := filepath.Join(runDir.path, evName)
	pycache := record.pycache()
	// A word may have replaced or removed the run directory or an ancestor, or planted a link or
	// other entry where the cleanup frame step writes: frame-cleanup, its records or the Python
	// cache. The instance must still be torn down, so the step then writes its evidence and its
	// Python bytecode to a new private folder instead, never through what the word planted, or
	// runs with bytecode disabled when no private folder can be made.
	replaced := runDir.verify() != nil
	if !replaced {
		runDir.restoreOwnerAccess()
	}
	earlier, err := startCleanupIn(record, runDir, replaced)
	if err != nil && !replaced && runDir.verify() != nil {
		// A process replaced or moved the run directory or a folder above it, such as runs, after
		// the check: the run is inconclusive anyway, so the teardown runs as for any replacement.
		replaced = true
		earlier, err = startCleanupIn(record, runDir, replaced)
	}
	if err != nil {
		return err
	}
	p, err := patterns(project)
	if err != nil {
		return err
	}
	if earlier {
		// An earlier attempt's teardown may have printed a secret that attempt never scanned;
		// this teardown rewrites the evidence, so hold the leak first.
		var prior Scan
		sub, openErr := runDir.openSubdir(evName)
		switch {
		case openErr == nil:
			prior, err = scanDir(sub, p, holdLeak(record, runDir, record.Run, "cleanup", Scan{}))
			// A verilex from before leaks were held redacted a teardown's leak and, when its
			// cleanup failed, saved it nowhere: only the marker it left shows the leak.
			if err == nil && prior.Cause() == "" && !slices.ContainsFunc(record.Held, func(h HeldLeak) bool { return h.Run == record.Run && h.Step == "cleanup" }) {
				prior.Leak = markedEntry(sub)
			}
			sub.close()
			if err != nil {
				return err
			}
		case errors.Is(openErr, fs.ErrPermission):
			prior.Unread = evName
		case !errors.Is(openErr, fs.ErrNotExist):
			return openErr
		}
		prior = prior.withLeak(heldCause(record, record.Run, "cleanup"))
		// Evidence verilex cannot read is a cause too, and this teardown may remove it.
		if err := holdCause(record, runDir, record.Run, "cleanup", prior, Scan{}); err != nil {
			return err
		}
	}
	blocked := ""
	var evDir *dirFD
	if !replaced {
		switch {
		case !runDir.ownEntry(evName, "stdout", "stderr", "exit"):
			blocked = evName
		case !runDir.ownEntry("pycache"):
			blocked = "pycache"
		default:
			evDir, err = runDir.mkdirOpen(evName, 0700)
			if errors.Is(err, errLink) {
				// A process planted a link or other entry at frame-cleanup after the check.
				blocked, evDir, err = evName, nil, nil
			}
			if err != nil {
				return err
			}
			if evDir != nil && cleanupFault != nil {
				cleanupFault(evDir.path)
			}
		}
	}
	defer func() { evDir.close() }()
	moved := ""
	var fallbackErr error
	var parent *dirFD
	defer func() {
		if parent != nil {
			_ = parent.removeAll("pycache")
			parent.close()
		}
	}()
	fallback := func() {
		moved, parent, fallbackErr = privateCleanupDir(runDir.path, record.Run)
		if fallbackErr == nil {
			evidence, pycache = filepath.Join(moved, evName), filepath.Join(moved, "pycache")
			if evDir, err = parent.mkdirOpen(evName, 0700); err != nil {
				moved, fallbackErr, evDir = "", err, nil
			}
		}
		if evDir == nil {
			evidence, pycache = "", ""
		}
	}
	if replaced || blocked != "" {
		fallback()
	}
	code, err := executeOrRefuse([]string{project.Frame("cleanup")}, evDir, environment(project, record, evidence, pycache, env), frameTimeout, "", false)
	if errors.Is(err, errRecordRefused) && !replaced && blocked == "" {
		// A process planted a link or other entry at a record in frame-cleanup after the check,
		// so the teardown did not start: it runs again with its evidence in a new private folder.
		evDir.close()
		// With no private folder, fallback leaves evDir as it is: the step then runs with no
		// evidence, never on the closed handle.
		// A run directory a process replaced or moved after the check is a replacement, named
		// as one, not a blocked frame-cleanup.
		evDir = nil
		if runDir.verify() != nil {
			replaced = true
		} else {
			blocked = evName
		}
		fallback()
		code, err = executeOrRefuse([]string{project.Frame("cleanup")}, evDir, environment(project, record, evidence, pycache, env), frameTimeout, "", false)
	}
	if errors.Is(err, errRecordRefused) {
		code, err = ptr(2), nil
	}
	exitErr := err
	if err != nil && !errors.Is(err, errExitUnsaved) {
		return err
	}
	f := Frame{Step: "cleanup", Exit: code, Evidence: evidence}
	// The instance is torn down, so nothing the run's frame steps and words started may run on:
	// each of them carries the run's VERILEX_RUN. A process launch left behind may have written
	// into a frame step's evidence after verilex scanned it, so each is scanned again once none
	// runs.
	lingering := stopLeftovers(0, 0, "VERILEX_RUN="+record.owner())
	if lingering != nil && !errors.Is(lingering, errLeftover) {
		return lingering
	}
	late, rescanErr := rescanFramesIn(record, runDir, stepIDs, p, earlier)
	if rescanErr != nil && !replaced {
		return rescanErr
	}
	if evDir != nil {
		f.Scan, err = scanDir(evDir, p, holdLeak(record, runDir, record.Run, "cleanup", Scan{}))
		if err != nil {
			return err
		}
		if evDir.verify() != nil && f.Unread == "" {
			f.Unread = evName
		}
		f.exitUnsaved(exitErr, evName)
	}
	if held := heldCause(record, record.Run, "cleanup"); f.Cause() == "" {
		f.Scan = held
	} else {
		f.Scan = f.withLeak(held)
	}
	if f.Cause() != "" && code != nil && *code == 0 {
		f.Exit = ptr(2)
	}
	record.Frame = append(record.Frame, f)
	record.Cleanup = "failed"
	if code != nil && *code == 0 {
		record.Cleanup = "done"
	}
	kept := !replaced
	// lostGreen is set when a green word's evidence is gone: no other cause of the run explains it.
	lostGreen := false
	if kept {
		for _, word := range live(record.Words) {
			name := filepath.Base(word.Evidence)
			sub, openErr := runDir.openSubdir(name)
			survived := openErr == nil
			if survived {
				if expected, ok := stepIDs[name]; ok && sub.id != expected {
					survived = false
				}
				if survived && (sub.verify() != nil || !sub.hasRegularFile("stdout")) {
					survived = false
				}
				sub.close()
			}
			if !survived {
				kept = false
				lostGreen = lostGreen || word.Verdict == verdict.Green
			}
		}
	}
	record.EvidenceKept = &kept
	if (code == nil || *code != 0) && (record.Verdict == nil || *record.Verdict == verdict.Green) {
		record.Verdict = ptr(verdict.Inconclusive)
		record.Reason = ptr("cleanup exited " + exitText(code) + "; the instance may outlive the run")
	}
	if !kept {
		// A run already inconclusive keeps its own cause, such as the word that replaced its
		// evidence with a link, which is why that evidence did not survive, unless a green word's
		// evidence is gone, which no such cause explains.
		if record.Verdict == nil || *record.Verdict != verdict.Inconclusive || lostGreen {
			record.Reason = ptr("evidence did not survive cleanup")
		}
		record.Verdict = ptr(verdict.Inconclusive)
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
	if replaced || blocked != "" {
		what := "run directory was replaced or removed"
		if !replaced {
			what = blocked + " was replaced or blocked"
		}
		var reason string
		switch {
		case moved != "" && (code == nil || *code != 0):
			reason = what + "; cleanup exited " + exitText(code) + "; the instance may outlive the run; cleanup evidence in " + moved
		case moved != "":
			reason = what + "; cleanup evidence in " + moved
		case code == nil || *code != 0:
			reason = what + "; cleanup exited " + exitText(code) + "; the instance may outlive the run"
		default:
			reason = what + "; could not create cleanup evidence folder under TMPDIR: " + fallbackErr.Error()
		}
		record.Verdict, record.Reason = ptr(verdict.Inconclusive), ptr(reason)
		if replaced {
			_ = saveIn(runDir, record)
			return errors.New(reason)
		}
	}
	return saveIn(runDir, record)
}

// privateCleanupDir creates a private directory for cleanup evidence when runPath or an ancestor
// above it was replaced or removed. When the runs directory itself is intact and writable, it
// creates <run>.cleanup-<hex> beside the run without following links; otherwise it falls back to
// a fresh directory under os.TempDir so nothing lands in a linked target.
func privateCleanupDir(runPath, runID string) (string, *dirFD, error) {
	if runsDir, err := openDir(filepath.Dir(runPath)); err == nil {
		for {
			var suffix [6]byte
			if _, err := rand.Read(suffix[:]); err != nil {
				runsDir.close()
				return "", nil, err
			}
			name := runID + ".cleanup-" + hex.EncodeToString(suffix[:])
			d, err := runsDir.mkdirNewOpen(name, 0700)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err == nil {
				runsDir.close()
				return d.path, d, nil
			}
			// runsDir may be read-only; fall through to os.TempDir.
			break
		}
		runsDir.close()
	}
	tmp, err := os.MkdirTemp("", "verilex-cleanup-"+runID+"-*")
	if err != nil {
		return "", nil, err
	}
	d, err := openDir(tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	return d.path, d, nil
}

// rescanFramesIn scans again the evidence of every frame step that ran on the record's instance:
// the record's own and those of the kept runs it continues, back to the launch. Every directory
// and record is opened through handles without following links. It records each cause on its frame
// step: in the record, or saved in the kept run's own record. It returns the first cause this scan
// found, or, when it found none, the first one an earlier cleanup found. A leak an interrupted
// cleanup held is restored to its frame step,
// because that cleanup may have redacted the secret before it saved the frame's record. A cause a
// cleanup by an older verilex saved on a kept run's frame step counts as found too, for the same
// reason, and is held before the next frame step is scanned. A run fails every frame step it finds
// a cause on, so a cause on a passing frame step is always a cleanup's. On a failed frame step it
// may be one the kept run found while it ran and reported, so it counts only when a cleanup ran on
// a run after that kept run without knowing it, or the frame step's evidence changed since (see
// startCleanupIn).
func rescanFramesIn(record *Record, runDir *dirFD, stepIDs map[string]dirID, patterns secrets, earlier bool) (string, error) {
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
	unknown := func(run, step string, s Scan, d *dirFD, evName string) bool {
		if len(cleaned) == 0 {
			return false
		}
		digest := evidenceDigestIn(d, evName)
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
	// cleanedRun: a cleanup ran on run itself, so its own failed cleanup may have redacted a leak.
	check := func(d *dirFD, ids map[string]dirID, run string, frames []Frame, kept, cleanedRun bool) (bool, error) {
		changed := false
		for i := range frames {
			evName := filepath.Base(frames[i].Evidence)
			stored := frames[i].Scan
			passed := frames[i].Exit != nil && *frames[i].Exit == 0
			// The newer of a cause an earlier cleanup saved on a kept frame step and the leak an
			// interrupted cleanup held: the held leak when the record still holds what it held
			// over, else the saved cause. It is held before the scan, which can fail.
			var earlierCause Scan
			h, ok := held[frameKey{run, frames[i].Step}]
			if kept && stored.Cause() != "" && (passed || unknown(run, frames[i].Step, stored, d, evName)) {
				earlierCause = stored
			}
			if ok && (earlierCause.Cause() == "" || h.Over != nil && *h.Over == stored) {
				earlierCause = h.Scan
			}
			// A verilex from before leaks were held redacted a late leak and, when its cleanup
			// failed, saved it nowhere: on a frame step with no cause, only its marker shows it.
			if earlierCause.Cause() == "" && stored.Cause() == "" && (len(cleaned) > 0 || cleanedRun) {
				if sub, err := d.openSubdir(evName); err == nil {
					earlierCause.Leak = markedEntry(sub)
					sub.close()
				}
			}
			if earlierCause.Cause() != "" {
				if err := holdCause(record, runDir, run, frames[i].Step, earlierCause, stored); err != nil {
					return false, err
				}
			}
			var found Scan
			sub, err := d.openSubdir(evName)
			if err != nil {
				if !errors.Is(err, fs.ErrPermission) {
					return false, err
				}
				found.Unread = evName
			} else {
				found, err = scanDir(sub, patterns, holdLeak(record, runDir, run, frames[i].Step, stored))
				idOK := true
				if ids != nil {
					if expected, ok := ids[evName]; ok && sub.id != expected {
						idOK = false
					}
				}
				// The frame's folder must still be the one scanned, at its name inside the run
				// directory's handle, wherever that directory itself was moved.
				if err == nil && (!idOK || !d.holds(evName, sub)) && found.Unread == "" {
					found.Unread = evName
				}
				sub.close()
				if err != nil {
					return false, err
				}
			}
			if found = found.withLeak(stored, earlierCause); found.Cause() != "" {
				if fresh == "" {
					fresh = found.Cause()
				}
			} else {
				found = earlierCause
			}
			if found.Cause() == "" {
				continue
			}
			if err := holdCause(record, runDir, run, frames[i].Step, found, stored); err != nil {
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
	if _, err := check(runDir, stepIDs, record.Run, record.Frame, false, false); err != nil {
		return "", err
	}
	if record.Continues == "" {
		return first, nil
	}
	runsDir, err := openDir(filepath.Dir(runDir.path))
	if err != nil {
		return "", err
	}
	defer runsDir.close()
	for previous := record.Continues; previous != ""; {
		earlierDir, err := runsDir.openSubdir(previous)
		if err != nil {
			return "", err
		}
		earlierRecord, err := readRecordIn(earlierDir, "run.json")
		if err != nil {
			earlierDir.close()
			return "", err
		}
		// A cleanup of a kept run that was interrupted held its leak on that run; a run that
		// continued it then inherited the leak.
		addHeld(earlierRecord.Held)
		if earlierRecord.Late != "" {
			if first == "" {
				first = earlierRecord.Late
			}
			if err := holdLate(record, runDir, earlierRecord.Late); err != nil {
				earlierDir.close()
				return "", err
			}
		}
		// A cleanup of the kept run that failed may have redacted a leak in the run's own frame
		// steps and saved it nowhere, so its marker is checked there too.
		cleanedRun := present(earlierDir, "frame-cleanup")
		changed, err := check(earlierDir, nil, earlierRecord.Run, earlierRecord.Frame, true, cleanedRun)
		if err == nil && changed {
			err = saveIn(earlierDir, &earlierRecord)
		}
		if err == nil && cleanedRun {
			cleaned = append(cleaned, earlierRecord.Known)
			// A cleanup of the kept run that failed after its teardown saved no cleanup frame
			// step, so nothing scanned that teardown's evidence: scan it as that run's.
			if !slices.ContainsFunc(earlierRecord.Frame, func(f Frame) bool { return f.Step == "cleanup" }) {
				_, err = check(earlierDir, nil, earlierRecord.Run, []Frame{{Step: "cleanup", Evidence: filepath.Join(earlierDir.path, "frame-cleanup")}}, true, true)
			}
		}
		earlierDir.close()
		if err != nil {
			return "", err
		}
		previous = earlierRecord.Continues
	}
	if fresh != "" {
		return fresh, nil
	}
	return first, nil
}

// startCleanupIn reports whether a cleanup ran on the record before this one. When none did, it
// saves on the record, before cleanup creates its frame-cleanup directory, the causes the kept runs
// it continues hold on failed frame steps (those the kept runs found while they ran), each with a
// digest of the step's evidence. A retry of this cleanup then counts as late another cause there,
// or the same cause in evidence that changed, such as a secret an older verilex's cleanup redacted.
// A kept record it cannot read fails the cleanup before teardown, so no attempt runs without it.
func startCleanupIn(record *Record, runDir *dirFD, replaced bool) (bool, error) {
	if startCleanupFault != nil {
		startCleanupFault(runDir.path)
	}
	if present(runDir, "frame-cleanup") {
		return true, nil
	}
	known := []HeldLeak{}
	if record.Continues != "" {
		// A run whose directory was replaced or removed ends inconclusive whatever the kept runs
		// hold, so a kept record it cannot reach through the moved path never stops the teardown.
		runsDir, err := openDir(filepath.Dir(runDir.path))
		if err != nil {
			return false, unlessReplaced(err, replaced)
		}
		defer runsDir.close()
		for previous := record.Continues; previous != ""; {
			earlierDir, err := runsDir.openSubdir(previous)
			if err != nil {
				return false, unlessReplaced(err, replaced)
			}
			earlier, err := readRecordIn(earlierDir, "run.json")
			if err != nil {
				earlierDir.close()
				return false, unlessReplaced(err, replaced)
			}
			for _, f := range earlier.Frame {
				if f.Cause() != "" && (f.Exit == nil || *f.Exit != 0) {
					known = append(known, HeldLeak{Run: earlier.Run, Step: f.Step, Scan: f.Scan, Digest: evidenceDigestIn(earlierDir, filepath.Base(f.Evidence))})
				}
			}
			earlierDir.close()
			previous = earlier.Continues
		}
	}
	if len(known) == 0 || slices.Equal(known, record.Known) {
		return false, nil
	}
	record.Known = known
	// The handle names the run directory wherever a word moved it, so the record goes there. A
	// removed directory cannot take it, and the instance must still be torn down.
	if err := saveIn(runDir, record); err != nil && !replaced {
		return false, err
	}
	return false, nil
}

// unlessReplaced is err, or nil when the run directory was replaced or removed.
func unlessReplaced(err error, replaced bool) error {
	if replaced {
		return nil
	}
	return err
}

// present reports whether name exists inside dir (or cannot be confirmed absent).
func present(dir *dirFD, name string) bool {
	_, err := dir.lstat(name)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// holdLeak saves, before cleanup redacts a leak it finds in frame evidence, the record cleanup ends
// as inconclusive with that leak and the frame step that held it. A cleanup killed or failed after
// the redaction no longer finds the secret when it is retried, so the leak and its frame must
// already be on the record.
func holdLeak(record *Record, runDir *dirFD, run, step string, over Scan) func(Scan) error {
	return func(found Scan) error {
		return holdCause(record, runDir, run, step, found, over)
	}
}

// heldCause is the cause the record holds for the run's frame step, if any.
func heldCause(record *Record, run, step string) Scan {
	for _, h := range record.Held {
		if h.Run == run && h.Step == step && h.Cause() != "" {
			return h.Scan
		}
	}
	return Scan{}
}

// holdCause holds found as the leak of the run's frame step, over the cause that frame step's
// record holds now.
func holdCause(record *Record, runDir *dirFD, run, step string, found, over Scan) error {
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
	// The handle names the run directory even when its path was moved or replaced, so the leak is
	// saved where a retry finds it once the directory is back. A save that fails stops the scan
	// before it redacts anything.
	return saveIn(runDir, record)
}

func holdLate(record *Record, runDir *dirFD, cause string) error {
	if cause == "" || record.Late != "" {
		return nil
	}
	record.Late = cause
	record.Verdict, record.Reason = ptr(verdict.Inconclusive), ptr(record.Late)
	return saveIn(runDir, record)
}

// environment is what a frame step or word runs with. Python keeps its bytecode in pycache,
// never beside the code: neither drift nor a stamp reads interpreter caches, so a cache in the
// checkout must never run in place of the code they fingerprint. When pycache is empty (such as
// fallback cleanup when no private folder can be made), Python writes no bytecode at all.
func environment(project dictionary.Project, record *Record, evidence, pycache string, change Env) []string {
	instance, _ := json.Marshal(record.Instance)
	values := map[string]string{"VERILEX_RUN": record.owner(), "VERILEX_PROJECT_ROOT": project.Root, "VERILEX_INSTANCE": string(instance), "VERILEX_EVIDENCE": evidence}
	order := []string{"VERILEX_RUN", "VERILEX_PROJECT_ROOT", "VERILEX_INSTANCE", "VERILEX_EVIDENCE"}
	drop := map[string]bool{}
	if pycache != "" {
		values["PYTHONPYCACHEPREFIX"] = pycache
		order = append(order, "PYTHONPYCACHEPREFIX")
	} else {
		drop["PYTHONPYCACHEPREFIX"] = true
		values["PYTHONDONTWRITEBYTECODE"] = "1"
		order = append(order, "PYTHONDONTWRITEBYTECODE")
	}
	env := []string{}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		if _, ok := values[key]; !ok && !drop[key] && !slices.Contains(change.Unset, key) {
			if _, ok = change.Set[key]; !ok {
				env = append(env, v)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(change.Set)) {
		env = append(env, key+"="+change.Set[key])
	}
	for _, key := range order {
		env = append(env, key+"="+values[key])
	}
	return env
}

// pycache is where Python keeps the bytecode of a run's frame steps and words.
func (r Record) pycache() string { return filepath.Join(r.Dir, "pycache") }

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

// evidenceDigestIn is a digest of the names, link targets, file sizes and times, and contents in
// the frame step's evidence folder name inside parent, read through handles without following
// links, or "" when it cannot be read whole. It matches the digest an earlier verilex took by path.
func evidenceDigestIn(parent *dirFD, name string) string {
	sub, err := parent.openSubdir(name)
	if err != nil {
		return ""
	}
	defer sub.close()
	h := sha256.New()
	if !digestTree(sub, ".", h) {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// digestTree adds dir, then each entry under it in name order, depth first, to h.
func digestTree(dir *dirFD, rel string, h hash.Hash) bool {
	fmt.Fprintf(h, "%q %v\n", rel, fs.ModeDir)
	entries, err := dir.readDir()
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(rel, name)
		st, err := dir.lstat(name)
		if err != nil {
			return false
		}
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFDIR:
			sub, err := dir.openSubdir(name)
			if err != nil {
				return false
			}
			ok := digestTree(sub, path, h)
			sub.close()
			if !ok {
				return false
			}
		case unix.S_IFLNK:
			target, err := dir.readlink(name)
			if err != nil {
				return false
			}
			fmt.Fprintf(h, "%q %v\n%q\n", path, fs.ModeSymlink, target)
		case unix.S_IFREG:
			f, err := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
			if err != nil {
				return false
			}
			// A redaction can restore the bytes a late write replaced, but it rewrites the file.
			info, err := f.Stat()
			if err == nil {
				fmt.Fprintf(h, "%q %v\n%d %d\n", path, fs.FileMode(0), info.Size(), info.ModTime().UnixNano())
				_, err = io.Copy(h, f)
			}
			f.Close()
			if err != nil {
				return false
			}
		case unix.S_IFIFO:
			fmt.Fprintf(h, "%q %v\n", path, fs.ModeNamedPipe)
		case unix.S_IFSOCK:
			fmt.Fprintf(h, "%q %v\n", path, fs.ModeSocket)
		case unix.S_IFCHR:
			fmt.Fprintf(h, "%q %v\n", path, fs.ModeDevice|fs.ModeCharDevice)
		default:
			fmt.Fprintf(h, "%q %v\n", path, fs.ModeDevice)
		}
	}
	return true
}

// markedEntry names the first entry under dir whose name or content holds the redaction marker,
// or "" when none does or dir cannot be read. It reads through handles without following links.
func markedEntry(dir *dirFD) string {
	entries, err := dir.readDir()
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, redacted) {
			return name
		}
		st, err := dir.lstat(name)
		if err != nil {
			continue
		}
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFDIR:
			if sub, err := dir.openSubdir(name); err == nil {
				found := markedEntry(sub)
				sub.close()
				if found != "" {
					return found
				}
			}
		case unix.S_IFREG:
			if fileHolds(dir, name, redacted) {
				return name
			}
		}
	}
	return ""
}

// fileHolds reports whether the regular file name inside dir holds text, reading it in bounded
// chunks without following links.
func fileHolds(dir *dirFD, name, text string) bool {
	file, err := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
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
