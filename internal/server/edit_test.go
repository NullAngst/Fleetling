package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/NullAngst/Fleetling/internal/compose"
	"github.com/NullAngst/Fleetling/internal/schedule"
)

// Back to the editor from the diff keeps what was typed, and the hash from
// when the editor was opened, so a change on disk since is still caught.
func TestBackToEditorKeepsText(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	updateStack(t, h, "app", "nginx:1")
	page := b.do("GET", "/stacks/app/edit", nil, nil).Body.String()
	hash := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(page)[1]
	form := url.Values{"csrf": {csrfRe.FindStringSubmatch(page)[1]}, "hash": {hash}, "env": {"KEY=typed\n"},
		"compose": {"services:\n  web:\n    image: nginx:typed\n"}, "step": {"review"}}
	if diff := b.do("POST", "/stacks/app/edit", form, nil).Body.String(); !strings.Contains(diff, `name="step" value="edit"`) {
		t.Error("the diff has no button that keeps the text")
	}
	form.Set("step", "edit")
	w := b.do("POST", "/stacks/app/edit", form, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("back to the editor: %d", w.Code)
	}
	for _, want := range []string{"nginx:typed", "KEY=typed", `name="hash" value="` + hash + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("editor lost %q", want)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(h.root, "app", "compose.yaml")); strings.Contains(string(got), "typed") {
		t.Error("going back wrote the file")
	}
}

// saveEdit posts text through the editor's save button.
func saveEdit(t *testing.T, b *browser, folder, composeText, envText string) (int, string) {
	t.Helper()
	page := b.do("GET", "/stacks/"+folder+"/edit", nil, nil).Body.String()
	hash := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(page)[1]
	w := b.do("POST", "/stacks/"+folder+"/edit", url.Values{"csrf": {csrfRe.FindStringSubmatch(page)[1]}, "hash": {hash},
		"compose": {composeText}, "env": {envText}, "step": {"save"}}, nil)
	return w.Code, w.Body.String()
}

// A compose.yaml that links to another file in the folder is edited
// through the link. One that links out of the folder is refused.
func TestEditThroughSymlinkedComposeFile(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	dir := updateStack(t, h, "app", "nginx:1")
	link, target := filepath.Join(dir, "compose.yaml"), filepath.Join(dir, "docker-compose.prod.yml")
	os.Rename(link, target)
	os.Symlink(filepath.Base(target), link)
	h.approve(dir)

	edited := "services:\n  web:\n    image: nginx:2\n"
	if code, body := saveEdit(t, b, "app", edited, ""); code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", code, body)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}
	if got, _ := os.ReadFile(target); string(got) != edited {
		t.Errorf("the file behind the link has %q", got)
	}
	f, _ := loadFolder(mustSettings(t, h), "app")
	if rs, err := h.s.reviewFor(context.Background(), f); err != nil || rs.State == reviewModified {
		t.Errorf("Fleetling's own save needs a review: %+v %v", rs, err)
	}

	outside := filepath.Join(t.TempDir(), "compose.yaml")
	os.WriteFile(outside, []byte(edited), 0o644)
	os.Remove(link)
	os.Symlink(outside, link)
	h.approve(dir)
	if code, _ := saveEdit(t, b, "app", "services: {web: {image: evil}}\n", ""); code == http.StatusSeeOther {
		t.Error("saved through a link that leaves the folder")
	}
	if got, _ := os.ReadFile(outside); string(got) != edited {
		t.Errorf("wrote outside the stack folder: %q", got)
	}
}

// A folder can hold an app's data before it becomes a stack. Its .env is
// never overwritten, and it is what the check reads when the box is empty.
func TestNewStackKeepsExistingEnv(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	dir := filepath.Join(h.root, "app")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=keep\n"), 0o600)
	form := url.Values{"csrf": {b.token("/stacks/new")}, "project": {"app"}, "engine": {"docker"},
		"compose": {"services:\n  app:\n    image: x\n"}, "env": {"SECRET=new\n"}}
	w := b.do("POST", "/stacks/new", form, nil)
	if w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), "already has a .env") {
		t.Errorf("create over an existing .env: %d", w.Code)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, ".env")); string(got) != "SECRET=keep\n" {
		t.Fatalf(".env is now %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "compose.yaml")); err == nil {
		t.Error("refused create wrote a compose file")
	}
	form.Set("env", "")
	if w := b.do("POST", "/stacks/new", form, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("create next to an existing .env: %d %s", w.Code, w.Body.String())
	}
	if got, _ := os.ReadFile(filepath.Join(dir, ".env")); string(got) != "SECRET=keep\n" {
		t.Errorf(".env is now %q", got)
	}
}

// A stack deleted by hand leaves its approved files and its schedule in
// the database. A new stack of the same name gets neither.
func TestRecreatedFolderStartsFresh(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	ctx := context.Background()
	dir := updateStack(t, h, "app", "old:1")
	os.WriteFile(filepath.Join(dir, "app.env"), []byte("OLD=1\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: old:1\n    env_file: app.env\n"), 0o644)
	h.approve(dir)
	h.s.store.SetSchedule(ctx, "app", schedule.Daily, true)
	os.RemoveAll(dir)

	// The new folder's app.env isn't the one that was approved.
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "app.env"), []byte("NEW=1\n"), 0o644)
	w := b.do("POST", "/stacks/new", url.Values{"csrf": {b.token("/stacks/new")}, "project": {"app"}, "engine": {"docker"},
		"compose": {"services:\n  web:\n    image: new:1\n    env_file: app.env\n"}}, nil)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	f, _ := loadFolder(mustSettings(t, h), "app")
	if rs, err := h.s.reviewFor(ctx, f); err != nil || rs.State == reviewModified {
		t.Errorf("a new stack was held against the old one's files: %+v %v", rs, err)
	}
	if sc, ok, _ := h.s.store.GetSchedule(ctx, "app"); ok && sc.Enabled {
		t.Errorf("the new stack took over the old one's update schedule: %+v", sc)
	}
}

// A file that shows up in a build context while the first deploy runs
// didn't come from Fleetling, so recording the deploy doesn't approve it.
func TestNewContextFileDuringDeployStaysFlagged(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	dir := filepath.Join(h.root, "app")
	os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	os.WriteFile(filepath.Join(dir, "src", "Dockerfile"), []byte("FROM scratch\nCOPY . /\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  app:\n    build: ./src\n"), 0o644)
	compose.WriteMeta(dir, &compose.Meta{Project: "app", Engine: "docker"}, compose.Owner{})
	h.approve(dir)
	t.Setenv("FAKE_UP_WRITES", filepath.Join(dir, "src", "dropped.sh"))
	w := b.do("POST", "/stacks/app/action/deploy", url.Values{"csrf": {b.token("/stacks/app")}}, nil)
	if exit := waitJob(t, h, w.Header().Get("Location")); exit != 0 {
		t.Fatalf("deploy exit %d", exit)
	}
	f, _ := loadFolder(mustSettings(t, h), "app")
	rs, err := h.s.reviewFor(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	if rs.State != reviewModified || len(rs.Changes) != 1 || rs.Changes[0].Path != "src/dropped.sh" {
		t.Errorf("state %q, changes %+v; want only src/dropped.sh flagged", rs.State, rs.Changes)
	}
	if m := approvedMetaOrFail(t, h, f); m.Deployed == nil || time.Since(*m.Deployed) > time.Minute {
		t.Errorf("the deploy itself wasn't recorded: %+v", m)
	}
}
