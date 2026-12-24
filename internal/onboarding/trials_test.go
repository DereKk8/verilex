package onboarding_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/DereKk8/verilex/internal/cli"
	"github.com/DereKk8/verilex/internal/glob"
	"github.com/DereKk8/verilex/internal/onboarding"
)

// When verilex cannot confirm that the processes earlier trials left behind stopped, such as a
// hidden process whose signal is denied, the trial blamed for it does not run alone: that process
// could start another one while the trial runs, so the trial keeps its first result and onboarding
// ends inconclusive. The test reaches the denied signal by making the stop fail and kill nothing.
func TestTrialDoesNotRunAloneWhenAnotherTrialsProcessDidNotStop(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux hides a process that is not dumpable")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	stops := 0
	stop := *onboarding.StopStrays
	*onboarding.StopStrays = func() error { stops++; return errors.New("a process the word started did not stop") }
	t.Cleanup(func() { *onboarding.StopStrays = stop })
	root, out := hiddenProduct(t)
	for range 2 {
		if code, stdout, stderr := verilex(t, "run", "store-open | item-stored apple | item-listed apple"); code != 0 {
			t.Fatalf("run: %d\n%s%s", code, stdout, stderr)
		}
	}
	code, stdout, stderr := verilex(t, "onboard", "store-open")
	if pid, err := strconv.Atoi(readOptional(filepath.Join(out, "hidden"))); err != nil || syscall.Kill(pid, 0) != nil {
		t.Fatalf("the hidden process did not run on: %q %v", readOptional(filepath.Join(out, "hidden")), err)
	}
	if code != 2 || !strings.HasPrefix(stdout, "inconclusive store-open: trial healthy store-open was inconclusive: store-open: a process the word started did not stop\n") {
		t.Fatalf("onboard: %d\n%s%s", code, stdout, stderr)
	}
	if stops != 1 {
		t.Errorf("stopped strays %d times, want 1", stops)
	}
	alone, err := glob.Under(filepath.Join(root, "..", "state", "tally", "onboarding", "store-open"), "*/trials/*-alone")
	if err != nil || len(alone) > 0 {
		t.Errorf("a trial ran alone while another trial's process still ran: %v %v", alone, err)
	}
}

// hiddenProduct copies the tally product into a temporary directory and works from it, with its
// state there too. Under a planted defect its launch leaves a hidden process, as ssh-agent serves
// an instance, while the healthy trial's store-open runs, by a handshake through files in the
// returned directory rather than by timing: store-open writes word and waits until verilex adopted
// the hidden process, which writes its pid to hidden.
func hiddenProduct(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "tally")
	if err = os.CopyFS(root, os.DirFS("../../tests/fixtures/tally")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "hidden")
	for _, dir := range []string{out, filepath.Join(base, "stores")} {
		if err = os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	appendTo(t, filepath.Join(root, ".verilex", "frame", "launch"), `import ctypes, sys, time
out = Path(os.environ["HIDDEN_OUT"])
if os.environ.get("TALLY_DEFECT"):
    for _ in range(500):
        if (out / "word").exists():
            break
        time.sleep(0.02)
    else:
        sys.exit("launch: no word")
    if os.fork() == 0:
        os.setsid()
        ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
        (out / "hidden.tmp").write_text(str(os.getpid()))
        (out / "hidden.tmp").rename(out / "hidden")
        time.sleep(30)
        os._exit(0)
`)
	word := filepath.Join(root, ".verilex", "words", "store-open", "run")
	text, err := os.ReadFile(word)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(word, []byte(strings.Replace(string(text), `result("pass"`, `import os, time
out = Path(os.environ["HIDDEN_OUT"])
if "01-healthy-store-open" in Path(os.environ["VERILEX_EVIDENCE"]).parts:
    (out / "word").touch()
    for _ in range(500):
        try:
            if open(f"/proc/{(out / 'hidden').read_text()}/stat").read().rsplit(")", 1)[1].split()[1] == str(os.getppid()):
                break
        except FileNotFoundError:
            pass
        time.sleep(0.02)
    else:
        result("fail", preconditions_held=False, detail="verilex did not adopt the hidden process")
result("pass"`, 1)), 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(readOptional(filepath.Join(out, "hidden"))); err == nil {
			syscall.Kill(pid, syscall.SIGKILL)
			syscall.Wait4(pid, nil, 0, nil)
		}
	})
	// python3 may be a version manager's shim that finds its Python below the real home, such as asdf's.
	python, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "bin")
	if err = os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(strings.TrimSpace(string(python)), filepath.Join(bin, "python3")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	// The scratch home keeps a verilex that ignores VERILEX_HOME out of the developer's own state folder.
	for key, value := range map[string]string{"HOME": filepath.Join(base, "user-home"), "PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "TALLY_DEFECT": "", "TALLY_SIMULATE_LOCK": "", "TALLY_ADOPT_STORE": "", "VERILEX_LEDGER": "", "VERILEX_USAGE_LEDGER": "", "HIDDEN_OUT": out, "VERILEX_HOME": filepath.Join(base, "state"), "TALLY_STORES": filepath.Join(base, "stores"), "XDG_CONFIG_HOME": filepath.Join(base, "config")} {
		t.Setenv(key, value)
	}
	return root, out
}

// verilex runs one verilex command in this process, as the verilex binary would.
func verilex(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := cli.Main(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func readOptional(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
