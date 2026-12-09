package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/ledger"
	"github.com/DereKk8/verilex/internal/ticket"
	"github.com/DereKk8/verilex/internal/verdict"
	"golang.org/x/sys/unix"
)

type Frame struct {
	Step     string `json:"step"`
	Exit     *int   `json:"exit"`
	Evidence string `json:"evidence"`
	Scan
}

// HeldLeak records the frame step whose late leak cleanup held before redacting it, so a retry
// after an interruption still attributes the leak to that frame step even when its record was not
// saved.
type HeldLeak struct {
	Run  string `json:"run"`
	Step string `json:"step"`
	Scan
	// Digest is, on a Known entry, a digest of the frame step's evidence when cleanup first
	// started; a cleanup that changed it since, such as an older verilex's redaction, makes the
	// cause count as late.
	Digest string `json:"digest,omitempty"`
	// Over is, on a Held entry, the cause the frame step's record held when cleanup held this
	// leak. A record that still holds it was not saved since, so the held leak is the newer one.
	Over *Scan `json:"over,omitempty"`
}

// ClaimRunFormat is the claim-run JSON contract. A different value is a breaking change.
const ClaimRunFormat = "verilex-claim-run-1"

// Request is the claim-plan input this run was given. An empty list means the caller passed none.
// Chain is the chain the caller gave, or null when verilex planned the chain from the claims and
// the changes, so a launcher reads from verilex, not from the agent, who wrote the chain.
type Request struct {
	Claims  []string `json:"claims"`
	Named   []string `json:"named"`
	Changed []string `json:"changed"`
	Chain   *string  `json:"chain"`
}

// Gaps is what a diff touched that no claim verdict of the run proves. Each entry is counted in
// the verdict's warning, as an uncovered claim is.
type Gaps struct {
	// Unmapped are diff entries, as given, that hit no word and no claim: a typo, or a change
	// nothing in .verilex depends on.
	Unmapped []string `json:"unmapped,omitempty"`
	// Unclaimed are touched words outside the chain that prove no claim.
	Unclaimed []string `json:"unclaimed,omitempty"`
	// Unrun are touched words outside the chain whose claim the chain proves through another word.
	Unrun []string `json:"unrun,omitempty"`
}

// Phrases counts each kind of gap for a warning, in a fixed order.
func (g Gaps) Phrases() []string {
	var phrases []string
	for _, kind := range []struct {
		n         int
		one, many string
	}{
		{len(g.Unmapped), "change no word covers", "changes no word covers"},
		{len(g.Unclaimed), "touched word with no claim", "touched words with no claim"},
		{len(g.Unrun), "touched word not run", "touched words not run"},
	} {
		if kind.n == 1 {
			phrases = append(phrases, "1 "+kind.one)
		} else if kind.n > 1 {
			phrases = append(phrases, fmt.Sprintf("%d %s", kind.n, kind.many))
		}
	}
	return phrases
}

// Uncovered is a touched claim this run did not prove, and the command that would prove it.
type Uncovered struct {
	Claim string `json:"claim"`
	Next  string `json:"next"`
}

// ClaimReport is one claim's verdict. Expected and Got are the failing link, set only when the
// claim is not green. Next is the command that retries it.
type ClaimReport struct {
	Claim    string          `json:"claim"`
	Proves   string          `json:"proves,omitempty"`
	Word     string          `json:"word"`
	Step     string          `json:"step"`
	Verdict  verdict.Verdict `json:"verdict"`
	Evidence string          `json:"evidence,omitempty"`
	Expected string          `json:"expected,omitempty"`
	Got      string          `json:"got,omitempty"`
	Next     string          `json:"next,omitempty"`
}

type WordRecord struct {
	Word       string   `json:"word"`
	Args       []string `json:"args"`
	Provides   []string `json:"provides"`
	Implements []string `json:"implements"`
	// Proves is the claim version the word proved (<claim>@<version>) and Entry the user entry
	// point it went through; both are empty for a word without a claim.
	Proves      string          `json:"proves,omitempty"`
	Entry       string          `json:"entry,omitempty"`
	Verdict     verdict.Verdict `json:"verdict"`
	Reported    string          `json:"reported,omitempty"`
	Reason      any             `json:"reason"`
	Observation any             `json:"observation"`
	Detail      any             `json:"detail"`
	Exit        *int            `json:"exit"`
	Seconds     float64         `json:"seconds"`
	Evidence    string          `json:"evidence"`
	Stamp       string          `json:"stamp,omitempty"`
	ReliesOn    string          `json:"relies_on,omitempty"`
	// ProvidesOnly marks a claim plan's step that ran only to provide a state another step
	// requires: it proves no claim, and its verdict is no claim's verdict.
	ProvidesOnly bool `json:"provides_only,omitempty"`
	// lingered marks a word that verilex made inconclusive because a process did not stop (see
	// Lingered); it is not recorded.
	lingered bool
}

type Record struct {
	Run      string `json:"run"`
	Project  string `json:"project"`
	Root     string `json:"root"`
	Chain    string `json:"chain"`
	Steps    int    `json:"steps"`
	Dir      string `json:"dir"`
	Started  string `json:"started"`
	Instance any    `json:"instance"`
	// Ticket is the resolved run ticket this run was given, if any.
	Ticket *ticket.Ticket `json:"ticket,omitempty"`
	// Owner is the run that launched the instance, when this run continues another's.
	Owner string `json:"owner,omitempty"`
	// Continues names the kept run whose instance this run drives; ContinuedBy, on that kept
	// run, names the run that took the instance over.
	Continues   string `json:"continues,omitempty"`
	ContinuedBy string `json:"continued_by,omitempty"`
	// History lists, in order, every word that has driven a kept instance, across the runs that
	// continued it; `verilex run --continue` decides from it what the instance already proves.
	History []ledger.Entry `json:"history,omitempty"`
	// Unrecorded holds, by slot, the passes a kept run proved until `verilex cleanup` ends it:
	// they enter the ledger then, and only when the run is not inconclusive.
	Unrecorded map[string]ledger.Entry `json:"unrecorded,omitempty"`
	// Ledger is the ledger directory a kept run used, so `verilex cleanup` records Unrecorded
	// there whatever VERILEX_LEDGER cleanup itself runs with.
	Ledger  string           `json:"ledger,omitempty"`
	Frame   []Frame          `json:"frame"`
	Words   []WordRecord     `json:"words"`
	Verdict *verdict.Verdict `json:"verdict"`
	Reason  *string          `json:"reason"`
	Skipped bool             `json:"skipped,omitempty"`
	Rerun   string           `json:"rerun,omitempty"`
	// Format, Requested and Touched are set on a claim-plan run, and on a chain run given a diff,
	// so a launcher can see what was asked, and who wrote the chain, without trusting the agent.
	// Format is verilex-claim-run-1.
	Format    string   `json:"format,omitempty"`
	Requested *Request `json:"requested,omitempty"`
	Touched   []string `json:"touched,omitempty"`
	Gaps
	// Warning, Uncovered and Claims are set when this run was given a diff or a claim plan.
	// Warning is empty when every touched claim was proved. Uncovered names touched claims this
	// run did not prove, each with the next command that would prove it. Claims is one verdict
	// per claim the chain proved or failed. All three are absent on a chain run given no diff.
	Warning      string        `json:"warning,omitempty"`
	Uncovered    []Uncovered   `json:"uncovered,omitempty"`
	Claims       []ClaimReport `json:"claims,omitempty"`
	Cleanup      string        `json:"cleanup"`
	EvidenceKept *bool         `json:"evidence_kept,omitempty"`
	Finished     string        `json:"finished,omitempty"`
	// Late is the first leak `verilex cleanup` found in frame evidence after the run. Cleanup
	// saves it, with the run inconclusive, before it redacts the secret, so a cleanup retried
	// after an interruption still knows of the leak.
	Late string `json:"late,omitempty"`
	// Held records each frame step whose late leak cleanup held before redacting it, so a retry
	// after a kill, a scan error or a failed kept-record save still records the leak on that frame.
	Held []HeldLeak `json:"held,omitempty"`
	// Known lists the causes the kept runs this run continues held on failed frame steps when
	// this verilex first started to clean the run up, before any cleanup had run on it. A cleanup
	// by an older verilex saved a late leak only on the kept run's frame step, so a retry counts a
	// cause on a failed frame step as late unless it is known (see rescanFrames).
	Known []HeldLeak `json:"known,omitempty"`
}

// StateHome is verilex's state directory: VERILEX_HOME when it is set, ~/.local/state/verilex otherwise.
// It is absolute, so the paths a run record keeps name the same files from any working directory.
func StateHome() string {
	home := os.Getenv("VERILEX_HOME")
	if home == "" {
		user, _ := os.UserHomeDir()
		home = filepath.Join(user, ".local", "state", "verilex")
	}
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	return home
}

func RunsDir(project dictionary.Project) string {
	return filepath.Join(StateHome(), project.Name, "runs")
}

// LedgerDir is where the project's ledger of passes lives: under VERILEX_LEDGER when it is set,
// so every instance pointed at one directory shares one ledger, and under the state home otherwise.
func LedgerDir(project dictionary.Project) string {
	if shared := os.Getenv("VERILEX_LEDGER"); shared != "" {
		if abs, err := filepath.Abs(shared); err == nil {
			shared = abs
		}
		return filepath.Join(shared, project.Name)
	}
	return filepath.Join(StateHome(), project.Name, "ledger")
}

func Save(dir string, record *Record) error {
	d, err := openDir(dir)
	if err != nil {
		return err
	}
	defer d.close()
	return saveIn(d, record)
}

// saveFault, when set, can fail a save before it writes anything. Only the test build sets it
// (faults.go), because nothing a word or a test can plant makes a save fail.
var saveFault func(dir string) error

func saveIn(dir *dirFD, record *Record) error {
	if saveFault != nil {
		if err := saveFault(dir.path); err != nil {
			return err
		}
	}
	// A word may have planted a directory at the record, which a rename cannot replace. A link or
	// any other entry there is replaced by the rename itself, never opened or written through.
	if st, err := dir.lstat("run.json"); err == nil && uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR {
		if err = dir.removeAll("run.json"); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return dir.swapFile("run.json", append(data, '\n'), 0600)
}

func ReadRecord(path string) (Record, error) {
	d, err := openDir(filepath.Dir(path))
	if err != nil {
		return Record{}, err
	}
	defer d.close()
	return readRecordIn(d, filepath.Base(path))
}

func readRecordIn(dir *dirFD, name string) (Record, error) {
	var record Record
	data, err := dir.readFileNoFollow(name)
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	// Runs recorded before the three verdicts carry pass, fail, blocked or unverified.
	if record.Verdict != nil {
		record.Verdict = ptr(verdict.Legacy(string(*record.Verdict)))
	}
	for i := range record.Words {
		record.Words[i].Verdict = verdict.Legacy(string(record.Words[i].Verdict))
	}
	return record, nil
}

// linkedRunDir refuses a run directory that is a link, by the run's name: verilex does not read a
// record through it, which could name another instance.
func linkedRunDir(id, path string) error {
	return fmt.Errorf("%s: run directory %s is a link, and verilex does not follow it; move the real directory back to tear its instance down", id, path)
}

func LoadRuns(project dictionary.Project) ([]Record, error) {
	runsDir, err := openDir(RunsDir(project))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Record{}, nil
		}
		return nil, err
	}
	defer runsDir.close()
	entries, err := runsDir.readDir()
	if err != nil {
		return nil, err
	}
	records := []Record{}
	for _, entry := range entries {
		name := entry.Name()
		st, err := runsDir.lstat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		kind := uint32(st.Mode) & unix.S_IFMT
		if kind == unix.S_IFLNK {
			return nil, linkedRunDir(name, filepath.Join(runsDir.path, name))
		}
		if kind != unix.S_IFDIR {
			continue
		}
		runDir, err := runsDir.openSubdir(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		r, err := readRecordIn(runDir, "run.json")
		runDir.close()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		records = append(records, r)
	}
	return records, nil
}

// now has a fixed-width fraction, so records started within one second still sort in time order.
func now() string       { return time.Now().UTC().Format("2006-01-02T15:04:05.000000000+00:00") }
func ptr[T any](v T) *T { return &v }
