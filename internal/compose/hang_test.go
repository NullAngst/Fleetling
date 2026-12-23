package compose

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func inTime(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is still waiting after 5s", what)
	}
}

// A container that mounts its stack folder can put a named pipe where a
// file should be. Opening one waits for a writer, which would hang the
// stacks page along with every action.
func TestNamedPipesDontHang(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"compose.yaml": "services:\n  a:\n    image: x\n    env_file: a.env\n    build: .\n",
		MetaFile:       "project = \"a\"\nengine = \"docker\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".env", "a.env", "Dockerfile"} {
		if err := syscall.Mkfifo(filepath.Join(dir, name), 0o644); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
	}
	inTime(t, "reading the folder", func() {
		f, ok := ReadFolder(dir)
		if !ok {
			t.Error("not a stack folder")
			return
		}
		snap, err := TakeSnapshot(f)
		if err != nil {
			t.Error(err)
		}
		for _, fs := range snap.Files {
			if fs.Path == ".env" && !fs.Exists {
				t.Error("the pipe doesn't show up as a change to .env")
			}
		}
	})
	inTime(t, "ReadFile", func() {
		if _, err := ReadFile(filepath.Join(dir, ".env")); err == nil {
			t.Error("read a pipe as a file")
		}
	})
}
