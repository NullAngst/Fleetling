package compose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A line longer than the limit is cut, and the command keeps running.
// Closing the pipe on it killed the command with a broken pipe.
func TestVeryLongLineDoesNotKillTheCommand(t *testing.T) {
	js := NewJobs(context.Background())
	j, err := js.Start(JobSpec{Target: "a", Steps: []Step{{Cmd: exec.Command("sh", "-c", "head -c 3000000 /dev/zero | tr '\\0' x; echo; echo after")}}})
	if err != nil {
		t.Fatal(err)
	}
	exit, err := j.Wait(context.Background())
	if err != nil || exit != 0 {
		t.Fatalf("exit %d, %v", exit, err)
	}
	lines := j.Tail(10)
	if !slices.Contains(lines, "after") {
		t.Error("the output after the long line is missing")
	}
	n := 0
	for _, l := range lines {
		n += strings.Count(l, "x")
	}
	if n < 3000000 {
		t.Errorf("%d of 3000000 characters kept", n)
	}
}

// Cancelling asks the command to stop first, so docker can stop the
// compose process it started.
func TestCommandsStopWithSIGTERM(t *testing.T) {
	dir := t.TempDir()
	bin, mark := filepath.Join(dir, "docker"), filepath.Join(dir, "mark")
	script := "#!/bin/sh\ntrap 'echo stopped > \"$MARK\"; exit 0' TERM\necho up\nwhile :; do sleep 0.05; done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARK", mark)
	ctx, cancel := context.WithCancel(context.Background())
	js := NewJobs(ctx)
	r := Runner{Docker: bin}
	j, err := js.Start(JobSpec{Target: "a", Steps: []Step{{Cmd: r.Plain(ctx, "unix:///x", false, "pull", "x")}}})
	if err != nil {
		t.Fatal(err)
	}
	for !slices.Contains(j.Tail(5), "up") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	dctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	if err := js.Drain(dctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Error("the command was killed without a chance to stop")
	}
	if _, err := js.Start(JobSpec{Target: "b"}); err != ErrClosing {
		t.Errorf("start after drain: %v", err)
	}
}

func TestDrainWaitsForDone(t *testing.T) {
	js := NewJobs(context.Background())
	logged := false
	if _, err := js.Start(JobSpec{Target: "a", Steps: []Step{{Run: func(context.Context, *Job) int { time.Sleep(50 * time.Millisecond); return 0 }}},
		Done: func(*Job) { time.Sleep(50 * time.Millisecond); logged = true }}); err != nil {
		t.Fatal(err)
	}
	if got := js.Active(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("active %q", got)
	}
	if err := js.Drain(context.Background()); err != nil || !logged {
		t.Errorf("drained before the job was logged (%v)", err)
	}
	if got := js.Active(); len(got) != 0 {
		t.Errorf("active after drain %q", got)
	}
}

func TestScrub(t *testing.T) {
	js := NewJobs(context.Background())
	j, _ := js.Start(JobSpec{Target: "a", Scrub: func(s string) string { return strings.ReplaceAll(s, "hunter2", "***") },
		Steps: []Step{{Cmd: exec.Command("sh", "-c", "echo cloning https://me:hunter2@x"), Show: "docker build"}}})
	j.Wait(context.Background())
	if out := strings.Join(j.Tail(10), "\n"); strings.Contains(out, "hunter2") || !strings.Contains(out, "me:***@x") {
		t.Errorf("output %q", out)
	}
}
