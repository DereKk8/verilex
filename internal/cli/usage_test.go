package cli

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/DereKk8/verilex/internal/runner"
	"github.com/DereKk8/verilex/internal/usage"
)

func TestUsageRemovesAStartRefusedDuringExecution(t *testing.T) {
	store := usage.Store{Dir: t.TempDir()}
	other := &usageCapture{store: store}
	other.begin(runner.Record{Run: "other"}, io.Discard)
	capture := &usageCapture{store: store}
	capture.begin(runner.Record{Run: "refused-continue"}, io.Discard)
	// Execute returns an empty record when another run took the kept instance
	// after Decide. The start has already been published at that point.
	capture.finish(runner.Record{}, io.Discard)
	report, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.Runs != 1 || report.Entries[0].Record.Run != "other" {
		t.Fatalf("refusal retained or another run removed: %+v", report)
	}
}

// readGit asks a slow Git to stop with SIGTERM, so Git's own handlers remove any lock it holds,
// and runs it without optional locks. The test sends the stop request itself once the fake Git
// has set its handler, so no deadline races the fake Git's start; the deadline only triggers the
// same request.
func TestReadGitAsksGitToStop(t *testing.T) {
	bin, mark := t.TempDir(), filepath.Join(t.TempDir(), "signal")
	fake := `#!/bin/sh
trap 'kill $!; echo "TERM $GIT_OPTIONAL_LOCKS" >"$MARK"; exit 143' TERM
sleep 10 >/dev/null 2>&1 &
echo ready
wait
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MARK", mark)
	cmd := readGit(context.Background(), t.TempDir(), "diff-index", "HEAD")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatalf("the fake Git wrote %q, %v, want ready", line, err)
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	got, err := os.ReadFile(mark)
	if err != nil || string(got) != "TERM 0\n" {
		t.Fatalf("the fake Git recorded %q, %v, want TERM 0", got, err)
	}
}
