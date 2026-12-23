package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NullAngst/Fleetling/internal/compose"
	"github.com/NullAngst/Fleetling/internal/engine"
	"github.com/NullAngst/Fleetling/internal/schedule"
	"github.com/NullAngst/Fleetling/internal/store"
	"github.com/NullAngst/Fleetling/internal/updater"
)

// selfHarness is a Fleetling running as the stack "fleetling", next to a
// stack "app" with one running service.
func selfHarness(t *testing.T) (*harness, *browser, *fakeEngine) {
	t.Helper()
	h := newHarness(t)
	b := h.browser()
	h.setUp(b)
	dir := updateStack(t, h, "fleetling", "fleetling:local")
	updateStack(t, h, "app", "app:latest")
	h.inCtr = true
	fe := h.engines[store.DefaultDockerHost]
	fe.mounts = []compose.Mount{{Type: "bind", Source: h.root, Destination: h.root}}
	fe.labels = map[string]string{"com.docker.compose.project": "fleetling", "com.docker.compose.project.working_dir": dir}
	fe.imageID = "sha256:self"
	fe.project = []engine.ProjectContainer{
		{Name: "fleetling-fleetling-1", Service: "fleetling", ImageID: "sha256:self", Running: true},
		{Name: "app-web-1", Service: "web", ImageID: "sha256:old", Running: true},
	}
	fe.images = map[string]engine.ImageInfo{"app:latest": {ID: "sha256:new"}}
	return h, b, fe
}

// blockJob keeps a job running on target until the returned func is called.
func blockJob(t *testing.T, h *harness, target string) func() {
	t.Helper()
	done := make(chan struct{})
	if _, err := h.s.jobs.Start(compose.JobSpec{Target: target, Before: func(context.Context, *compose.Job) error {
		<-done
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	return func() {
		close(done)
		waitDone(h, target)
	}
}

func helperRuns(h *harness) int {
	log, _ := os.ReadFile(h.dockerLog)
	return strings.Count(string(log), "--name "+updater.HelperName)
}

// Replacing Fleetling's container kills every compose command it runs, so
// the update button waits for them.
func TestSelfUpdateRefusedWhileActionsRun(t *testing.T) {
	h, b, _ := selfHarness(t)
	tok := b.token("/stacks/fleetling")
	finish := blockJob(t, h, "app")
	w := b.do("POST", "/stacks/fleetling/action/update", url.Values{"csrf": {tok}}, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "actions are still running (app)") {
		t.Errorf("update with an action running: %d %s", w.Code, w.Body.String())
	}
	if helperRuns(h) != 0 {
		t.Error("the helper started")
	}
	finish()
	if w := b.do("POST", "/stacks/fleetling/action/update", url.Values{"csrf": {tok}}, nil); w.Code != http.StatusSeeOther {
		t.Errorf("update with nothing running: %d %s", w.Code, w.Body.String())
	}
}

// The other way around: once the helper runs, nothing new starts. When the
// helper is gone and Fleetling is still here, everything works again.
func TestNoActionsWhileHelperRuns(t *testing.T) {
	_, b, fe := selfHarness(t)
	if w := b.do("POST", "/stacks/fleetling/action/update", url.Values{"csrf": {b.token("/stacks/fleetling")}}, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	fe.exists = map[string]bool{updater.HelperName: true}
	tok := b.token("/stacks/app")
	w := b.do("POST", "/stacks/app/action/restart", url.Values{"csrf": {tok}}, nil)
	if w.Code == http.StatusSeeOther || !strings.Contains(w.Body.String(), "about to replace Fleetling") {
		t.Errorf("restart while the helper runs: %d %s", w.Code, w.Body.String())
	}
	fe.exists = nil
	if w := b.do("POST", "/stacks/app/action/restart", url.Values{"csrf": {tok}}, nil); w.Code != http.StatusSeeOther {
		t.Errorf("restart after the helper is gone: %d %s", w.Code, w.Body.String())
	}
}

// Every daily schedule falls due at 04:00, Fleetling's own included. It
// goes last, or it would kill the other stacks' updates halfway.
func TestScheduledSelfUpdateGoesLast(t *testing.T) {
	h, _, _ := selfHarness(t)
	ctx := context.Background()
	for _, n := range []string{"app", "fleetling"} {
		h.s.store.SetSchedule(ctx, n, schedule.Daily, true)
	}
	finish := blockJob(t, h, "other") // stands in for a slow pull
	at := time.Date(2026, 11, 12, 4, 0, 0, 0, time.Local)
	if got := strings.Join(h.s.runSchedules(at), ","); got != "app" {
		t.Errorf("04:00 started %q, want only app", got)
	}
	waitDone(h, "app")
	if got := h.s.runSchedules(at.Add(time.Minute)); len(got) != 0 || helperRuns(h) != 0 {
		t.Errorf("04:01 with a job running started %v, helper runs %d", got, helperRuns(h))
	}
	finish()
	if got := strings.Join(h.s.runSchedules(at.Add(2*time.Minute)), ","); got != "fleetling" || helperRuns(h) != 1 {
		t.Errorf("04:02 started %q, helper runs %d", got, helperRuns(h))
	}
	if got := h.s.runSchedules(at.Add(3 * time.Minute)); len(got) != 0 || helperRuns(h) != 1 {
		t.Errorf("04:03 started %v again", got)
	}
}
