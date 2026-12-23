package compose

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// A Snapshot records the files a stack's deployment is made from, as
// Fleetling last wrote or approved them. Before any compose action the
// stack's files are compared against it. A container that bind-mounts its
// own stack folder can rewrite these files, and without the check the next
// deploy (or a scheduled update) would run whatever it wrote.
//
// Covered: the compose file, .env, .fleetling.toml, every env_file a
// service names, every file pulled in with include:, every extends:
// file, and every local build context with its Dockerfile (see
// buildctx.go). Not covered: the files behind configs:/secrets:, which
// apps often own and rewrite, and git build contexts, which are fetched
// fresh on each build.

// Snapshot is the recorded state of a stack's deployment files.
type Snapshot struct {
	Files []FileState `json:"files"`
	// BuildPartial is set when a build context was bigger than the caps
	// and only part of it was recorded.
	BuildPartial bool `json:"build_partial,omitempty"`
}

// FileState is one file in a snapshot. Content is kept so a review can
// show a diff; files over maxSnapshotContent are kept as a hash only.
type FileState struct {
	Path     string `json:"path"` // relative to the stack folder when inside it
	Exists   bool   `json:"exists"`
	SHA256   string `json:"sha256,omitempty"`
	Content  string `json:"content,omitempty"`
	TooLarge bool   `json:"too_large,omitempty"`
}

const maxSnapshotContent = 1 << 20

// TakeSnapshot reads the current deployment files of a stack folder.
func TakeSnapshot(f Folder) (Snapshot, error) {
	paths := []string{MetaFile, ".env"}
	var composeText []byte
	if f.ComposeFile != "" {
		paths = append([]string{f.ComposeFile}, paths...)
		if b, err := ReadFile(filepath.Join(f.Dir, f.ComposeFile)); err == nil {
			composeText = b
			paths = append(paths, referencedFiles(b)...)
		}
	}
	seen := map[string]bool{}
	var snap Snapshot
	for _, p := range paths {
		abs := p
		if !filepath.IsAbs(p) {
			abs = filepath.Join(f.Dir, p)
		}
		abs = filepath.Clean(abs)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		fs, err := fileState(abs)
		if err != nil {
			return Snapshot{}, err
		}
		fs.Path = displayPath(f.Dir, abs)
		snap.Files = append(snap.Files, fs)
	}
	if composeText != nil {
		ctxFiles, partial, err := contextFiles(composeText, f.Dir)
		if err != nil {
			return Snapshot{}, fmt.Errorf("read build context: %w", err)
		}
		snap.BuildPartial = partial
		for _, cf := range ctxFiles {
			if !seen[filepath.Join(f.Dir, cf.Path)] && !seen[cf.Path] {
				snap.Files = append(snap.Files, cf)
			}
		}
	}
	return snap, nil
}

func displayPath(dir, abs string) string {
	if rel, err := filepath.Rel(dir, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return abs
}

// fileState hashes one file, following symlinks: what matters is the
// content Compose will read. A folder where a file should be counts as a
// change too.
func fileState(path string) (FileState, error) {
	fh, err := openFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return FileState{}, nil
	}
	if err != nil {
		return FileState{}, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return FileState{}, err
	}
	if !fi.Mode().IsRegular() {
		return FileState{Exists: true, SHA256: "not a regular file: " + fi.Mode().Type().String()}, nil
	}
	h := sha256.New()
	var buf strings.Builder
	w := io.Writer(h)
	if fi.Size() <= maxSnapshotContent {
		w = io.MultiWriter(h, &buf)
	}
	if _, err := io.Copy(w, fh); err != nil {
		return FileState{}, err
	}
	st := FileState{Exists: true, SHA256: hex.EncodeToString(h.Sum(nil))}
	if fi.Size() <= maxSnapshotContent && buf.Len() <= maxSnapshotContent {
		st.Content = buf.String()
	} else {
		st.TooLarge = true
	}
	return st, nil
}

// StateOf is the FileState of a file holding exactly data. It is how a
// snapshot records a file Fleetling wrote itself: from the bytes it wrote,
// not from a later read of the disk that something else could have
// changed in between.
func StateOf(data []byte) FileState {
	sum := sha256.Sum256(data)
	st := FileState{Exists: true, SHA256: hex.EncodeToString(sum[:])}
	if len(data) <= maxSnapshotContent {
		st.Content = string(data)
	} else {
		st.TooLarge = true
	}
	return st
}

// referencedFiles lists the extra files a compose file reads: env_file,
// include and extends. Paths are as written; relative ones resolve against
// the stack folder, the same as Compose resolves them.
func referencedFiles(composeText []byte) []string {
	root, err := YAMLRoot(composeText)
	if err != nil {
		return nil
	}
	var out []string
	add := func(p string) {
		if p != "" && !strings.Contains(p, "$") {
			out = append(out, p)
		}
	}
	for _, it := range Items(MapValue(root, "include")) {
		for _, p := range includePaths(it) {
			add(p)
		}
		for _, p := range envFiles(MapValue(it, "env_file")) {
			add(p)
		}
	}
	for _, svc := range Pairs(MapValue(root, "services")) {
		for _, p := range envFiles(MapValue(svc.Value, "env_file")) {
			add(p)
		}
		add(Scalar(MapValue(MapValue(svc.Value, "extends"), "file")))
	}
	return out
}

// includePaths reads one include: entry, a path or {path: a} or
// {path: [a, b]}.
func includePaths(n *yaml.Node) []string {
	if n.Kind == yaml.MappingNode {
		n = MapValue(n, "path")
	}
	return scalars(n)
}

// envFiles reads env_file: path | [path, ...] | [{path: ..., required: false}, ...]
func envFiles(n *yaml.Node) []string {
	var out []string
	for _, it := range Items(n) {
		if it.Kind == yaml.MappingNode {
			it = MapValue(it, "path")
		}
		out = append(out, scalars(it)...)
	}
	if n != nil && n.Kind == yaml.ScalarNode {
		out = scalars(n)
	}
	return out
}

// scalars reads a value that may be one string or a list of them.
func scalars(n *yaml.Node) []string {
	if s := Scalar(n); s != "" {
		return []string{s}
	}
	var out []string
	for _, it := range Items(n) {
		if s := Scalar(it); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// FileChange is one file that differs between an approved snapshot and now.
type FileChange struct {
	Path     string
	Kind     string // "changed", "added", "removed"
	Old      FileState
	New      FileState
	Diffable bool // both sides have content to show
}

// Changes lists the differences from approved to current, in a stable
// order. An empty result means nothing changed.
func Changes(approved, current Snapshot) []FileChange {
	idx := func(s Snapshot) map[string]FileState {
		m := map[string]FileState{}
		for _, f := range s.Files {
			m[f.Path] = f
		}
		return m
	}
	a, c := idx(approved), idx(current)
	var paths []string
	for p := range a {
		paths = append(paths, p)
	}
	for p := range c {
		if _, ok := a[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	var out []FileChange
	for _, p := range paths {
		o, n := a[p], c[p]
		if o.Exists == n.Exists && o.SHA256 == n.SHA256 {
			continue
		}
		ch := FileChange{Path: p, Old: o, New: n, Kind: "changed"}
		switch {
		case !o.Exists:
			ch.Kind = "added"
		case !n.Exists:
			ch.Kind = "removed"
		}
		ch.Diffable = !o.TooLarge && !n.TooLarge
		out = append(out, ch)
	}
	return out
}

// Fingerprint is a short stable digest of a snapshot, used to make sure an
// approval covers exactly the files the reviewer saw.
func (s Snapshot) Fingerprint() string {
	h := sha256.New()
	for _, f := range s.Files {
		io.WriteString(h, f.Path+"\x00")
		if f.Exists {
			io.WriteString(h, f.SHA256)
		} else {
			io.WriteString(h, "-")
		}
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}
