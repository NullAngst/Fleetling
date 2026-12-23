// Package server is the web app: routes, middleware, sessions, CSRF and the
// page handlers.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/NullAngst/Fleetling/internal/auth"
	"github.com/NullAngst/Fleetling/internal/compose"
	"github.com/NullAngst/Fleetling/internal/convert"
	"github.com/NullAngst/Fleetling/internal/engine"
	"github.com/NullAngst/Fleetling/internal/registry"
	"github.com/NullAngst/Fleetling/internal/release"
	"github.com/NullAngst/Fleetling/internal/store"
	"github.com/NullAngst/Fleetling/web"
)

// Config is everything the server needs that does not live in the database.
type Config struct {
	DefaultRoot    string // FLEETLING_ROOT, pre-fills first-run setup
	DataDir        string // FLEETLING_DATA, shown on the settings page
	Version        string
	TrustedProxies []netip.Prefix
	Logger         *slog.Logger
	DockerBin      string   // docker CLI to run, "docker" from PATH by default
	NoScheduler    bool     // tests drive runSchedules by hand
	Origins        []string // FLEETLING_ORIGINS: extra exact origins a reverse proxy serves Fleetling under
}

// Engine is the part of engine.Client the server uses. Tests swap in a fake.
type Engine interface {
	Identify(ctx context.Context) (engine.Info, error)
	ComposeContainers(ctx context.Context, slot string) ([]compose.Container, error)
	ContainerMounts(ctx context.Context, id string) ([]compose.Mount, error)
	ContainerLabels(ctx context.Context, id string) (map[string]string, error)
	Containers(ctx context.Context) ([]engine.ContainerRow, error)
	Inspect(ctx context.Context, id string) (engine.Detail, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string) error
	Restart(ctx context.Context, id string) error
	Kill(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
	SetRestartPolicy(ctx context.Context, id, name string, max int) error
	SystemInfo(ctx context.Context) (engine.SystemInfo, error)
	Logs(ctx context.Context, id string, tty bool, o engine.LogOptions, emit func(stderr bool, line string)) error
	Stats(ctx context.Context, id string) (engine.Stats, error)
	Shell(ctx context.Context, id string, cmd []string, user string, cols, rows uint) (*engine.Exec, error)
	ImageEnv(ctx context.Context, ref string) ([]string, error)
	Networks(ctx context.Context) ([]engine.NetworkRow, error)
	CreateNetwork(ctx context.Context, s engine.NetworkSpec) (string, []string, error)
	RemoveNetwork(ctx context.Context, id string) error
	ConnectNetwork(ctx context.Context, netID, ctr, ip string, aliases []string) error
	DisconnectNetwork(ctx context.Context, netID, ctr string) error
	Images(ctx context.Context) ([]engine.ImageRow, error)
	RemoveImage(ctx context.Context, ref string) error
	PruneImages(ctx context.Context, all bool) (int, uint64, error)
	Volumes(ctx context.Context) ([]engine.VolumeRow, error)
	RemoveVolume(ctx context.Context, name string) error
	PruneVolumes(ctx context.Context, all bool) (int, uint64, error)
	ProjectContainers(ctx context.Context, project string) ([]engine.ProjectContainer, error)
	ImageInfo(ctx context.Context, ref string) (engine.ImageInfo, error)
	Exists(ctx context.Context, nameOrID string) (bool, error)
	Close() error
}

// Server is the Fleetling web app.
type Server struct {
	cfg     Config
	log     *slog.Logger
	store   *store.Store
	tmpl    map[string]*template.Template
	limiter *auth.Limiter
	handler http.Handler
	runner  compose.Runner
	jobs    *compose.Jobs
	base    context.Context // ends at shutdown; running actions use it

	// Hooks, replaced in tests.
	newEngine   func(endpoint string) (Engine, error)
	inContainer func() bool
	selfIDs     func() []string
	listIfaces  func(ctx context.Context, st store.Settings, slot string) ([]string, error)
	checkUnit   func(ctx context.Context, st store.Settings, unit string) (bool, error) // nil runs the real check
	now         func() time.Time
	mountInfo   string                       // mount table for the deletion rules, "" for the real one
	devOf       func(string) (uint64, error) // device IDs for the deletion rules, nil for the real ones

	imp   importState
	tools convert.Tools // docker, podlet and kompose for the converter
	reg   *registry.Checker
	rel   *release.Checker // GitHub, for Fleetling's own version
	start time.Time        // when this process started, for the About page

	boot string // random per process; /healthz sends it so the update page sees the new process

	mu         sync.RWMutex
	secret     []byte
	setUp      bool                 // a password exists
	setupToken string               // one-time token for first-run setup, empty once set up
	revoked    map[string]time.Time // logged-out session IDs (hex) until they'd expire anyway

	socks socketSet // live websockets, closed when their session ends

	trialMu sync.Mutex // the Portainer trial record; see trial.go

	helper  helperWatch // the update helper this process started, if any
	selfDue string      // Fleetling's own folder, due for an update; only the scheduler touches it
}

var errNotInContainer = errors.New("not running in a container")

// New loads state from the store and builds the handler.
func New(ctx context.Context, cfg Config, st *store.Store) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	tmpl, err := loadTemplates(web.FS)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:         cfg,
		log:         cfg.Logger,
		store:       st,
		tmpl:        tmpl,
		limiter:     auth.NewLimiter(5, 15*time.Minute, 15*time.Minute),
		newEngine:   func(ep string) (Engine, error) { return engine.New(ep) },
		inContainer: engine.InContainer,
		selfIDs:     engine.SelfIDCandidates,
		now:         time.Now,
		runner:      compose.Runner{Docker: cfg.DockerBin},
		tools:       convert.Tools{Docker: cfg.DockerBin},
		reg:         registry.NewChecker(),
		rel:         release.New("Fleetling/" + cfg.Version + " (+https://github.com/" + release.Repo + ")"),
		start:       time.Now(),
		jobs:        compose.NewJobs(ctx),
		base:        ctx,
		boot:        hex.EncodeToString(randomBytes(8)),
	}

	secretHex, ok, err := st.Get(ctx, store.KeySessionSecret)
	if err != nil {
		return nil, err
	}
	if ok {
		s.secret, err = hex.DecodeString(secretHex)
	}
	if !ok || err != nil || len(s.secret) < 32 {
		if err := s.rotateSecret(ctx); err != nil {
			return nil, err
		}
	}
	if s.revoked, err = st.RevokedSessions(ctx, s.now()); err != nil {
		return nil, err
	}
	_, s.setUp, err = st.Get(ctx, store.KeyPasswordHash)
	if err != nil {
		return nil, err
	}
	if !s.setUp {
		s.setupToken = hex.EncodeToString(randomBytes(12))
	}
	s.listIfaces = s.hostInterfaces
	s.jobs.Gate = s.helperGate
	s.handler = s.routes()
	go s.pruneLoop()
	go s.releaseLoop()
	if !cfg.NoScheduler {
		s.reconcileSelfUpdate(ctx)
		go s.scheduleLoop()
	}
	return s, nil
}

// Drain waits for running actions to stop and log their result. Call it
// after the context given to New has ended and before closing the store.
func (s *Server) Drain(ctx context.Context) error { return s.jobs.Drain(ctx) }

// pruneLoop trims the action log to its retention once at startup and then
// daily.
func (s *Server) pruneLoop() {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		if n, err := s.store.PruneActions(s.base, s.now().Add(-store.ActionRetention)); err != nil {
			if s.base.Err() == nil {
				s.log.Error("prune action log", "err", err)
			}
		} else if n > 0 {
			s.log.Info("pruned action log", "removed", n)
		}
		// Revoked sessions past their expiry no longer need remembering.
		s.mu.Lock()
		rv := map[string]time.Time{}
		for k, v := range s.revoked {
			if v.After(s.now()) {
				rv[k] = v
			}
		}
		if len(rv) != len(s.revoked) {
			if err := s.store.SetRevokedSessions(s.base, rv, s.now()); err == nil {
				s.revoked = rv
			} else if s.base.Err() == nil {
				s.log.Error("prune revoked sessions", "err", err)
			}
		}
		s.mu.Unlock()
		select {
		case <-t.C:
		case <-s.base.Done():
			return
		}
	}
}

// SetupToken is the one-time first-run token, or "" once a password exists.
// main prints it to the log.
func (s *Server) SetupToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.setupToken
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(web.FS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler(static)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		// A random ID per process, not the version: the self-update page
		// waits for a different process to answer, which also covers a
		// rollback to the same version.
		w.Header().Set("X-Fleetling-Boot", s.boot)
		fmt.Fprintln(w, "ok")
	})

	mux.HandleFunc("GET /setup", s.setupForm)
	mux.HandleFunc("POST /setup", s.setupSubmit)
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("POST /logout", s.requireAuth(s.logout))

	mux.HandleFunc("GET /{$}", s.requireAuth(s.stacksPage))
	mux.HandleFunc("GET /stacks/new", s.requireAuth(s.newStackForm))
	mux.HandleFunc("POST /stacks/new", s.requireAuth(s.newStackSubmit))
	mux.HandleFunc("POST /stacks/detect", s.requireAuth(s.stackDetect))
	mux.HandleFunc("GET /stacks/{folder}", s.requireAuth(s.stackPage))
	mux.HandleFunc("GET /stacks/{folder}/engine", s.requireAuth(s.engineMovePage))
	mux.HandleFunc("POST /stacks/{folder}/engine", s.requireAuth(s.engineMove))
	mux.HandleFunc("GET /stacks/{folder}/edit", s.requireAuth(s.editForm))
	mux.HandleFunc("POST /stacks/{folder}/edit", s.requireAuth(s.editSubmit))
	mux.HandleFunc("POST /stacks/{folder}/manage", s.requireAuth(s.manageStack))
	mux.HandleFunc("GET /stacks/{folder}/review", s.requireAuth(s.reviewPage))
	mux.HandleFunc("POST /stacks/{folder}/review", s.requireAuth(s.reviewApprove))
	mux.HandleFunc("POST /stacks/{folder}/action/{action}", s.requireAuth(s.stackAction))
	mux.HandleFunc("GET /stacks/{folder}/remove", s.requireAuth(s.stackRemovePage))
	mux.HandleFunc("POST /stacks/{folder}/remove", s.requireAuth(s.stackRemove))
	mux.HandleFunc("POST /stacks/{folder}/schedule", s.requireAuth(s.scheduleSave))
	mux.HandleFunc("POST /stacks/{folder}/update-now", s.requireAuth(s.updateNow))
	mux.HandleFunc("GET /stacks/{folder}/updates/check", s.requireAuth(s.updateCheck))
	mux.HandleFunc("GET /stacks/{folder}/build", s.requireAuth(s.stackBuildPage))
	mux.HandleFunc("POST /stacks/{folder}/build", s.requireAuth(s.stackBuild))
	mux.HandleFunc("GET /convert", s.requireAuth(s.convertPage))
	mux.HandleFunc("POST /convert", s.requireAuth(s.convertSubmit))
	mux.HandleFunc("GET /builds", s.requireAuth(s.buildsPage))
	mux.HandleFunc("POST /builds", s.requireAuth(s.buildsSubmit))
	mux.HandleFunc("POST /builds/recipes/{name}/run", s.requireAuth(s.recipeRun))
	mux.HandleFunc("POST /builds/recipes/{name}/delete", s.requireAuth(s.recipeDelete))
	mux.HandleFunc("GET /jobs/{id}", s.requireAuth(s.jobPage))
	mux.HandleFunc("GET /jobs/{id}/ws", s.requireAuth(s.jobSocket))
	mux.HandleFunc("GET /actions", s.requireAuth(s.actionLog))
	mux.HandleFunc("GET /stacks/{folder}/logs/ws", s.requireAuth(s.stackLogsSocket))
	mux.HandleFunc("GET /import", s.requireAuth(s.importPage))
	mux.HandleFunc("POST /import/connect", s.requireAuth(s.importConnect))
	mux.HandleFunc("POST /import/endpoint", s.requireAuth(s.importEndpoint))
	mux.HandleFunc("POST /import/offline", s.requireAuth(s.importOffline))
	mux.HandleFunc("POST /import/apply", s.requireAuth(s.importApply))
	mux.HandleFunc("POST /import/reset", s.requireAuth(s.importReset))
	mux.HandleFunc("POST /import/retire", s.requireAuth(s.importRetire))
	mux.HandleFunc("GET /import/trial", s.requireAuth(s.trialPage))
	mux.HandleFunc("GET /updates", s.requireAuth(s.updatesPage))
	mux.HandleFunc("GET /updates/fleetling", s.requireAuth(s.updatesFleetling))
	mux.HandleFunc("GET /updates/stack/{folder}", s.requireAuth(s.updatesStack))
	mux.HandleFunc("GET /updates/container/{slot}/{id}", s.requireAuth(s.updatesContainer))
	mux.HandleFunc("POST /updates/check", s.requireAuth(s.updatesCheckNow))
	mux.HandleFunc("POST /updates/github", s.requireAuth(s.updatesGitHub))
	mux.HandleFunc("POST /updates/all", s.requireAuth(s.updatesAll))
	mux.HandleFunc("GET /about", s.requireAuth(s.aboutPage))
	mux.HandleFunc("POST /import/trial/revert", s.requireAuth(s.trialRevert))
	mux.HandleFunc("POST /import/trial/finish", s.requireAuth(s.trialFinish))
	mux.HandleFunc("GET /networks", s.requireAuth(s.networksPage))
	mux.HandleFunc("GET /networks/new", s.requireAuth(s.networkForm))
	mux.HandleFunc("POST /networks/new", s.requireAuth(s.networkCreate))
	mux.HandleFunc("POST /networks/ifaces", s.requireAuth(s.networkIfaces))
	mux.HandleFunc("POST /networks/{slot}/{id}/remove", s.requireAuth(s.networkRemove))
	mux.HandleFunc("POST /networks/{slot}/{id}/connect", s.requireAuth(s.networkConnect))
	mux.HandleFunc("POST /networks/{slot}/{id}/disconnect", s.requireAuth(s.networkDisconnect))
	mux.HandleFunc("GET /images", s.requireAuth(s.imagesPage))
	mux.HandleFunc("POST /images/{slot}/pull", s.requireAuth(s.imagePull))
	mux.HandleFunc("POST /images/{slot}/remove", s.requireAuth(s.imageRemove))
	mux.HandleFunc("POST /images/{slot}/prune", s.requireAuth(s.imagePrune))
	mux.HandleFunc("GET /volumes", s.requireAuth(s.volumesPage))
	mux.HandleFunc("POST /volumes/{slot}/remove", s.requireAuth(s.volumeRemove))
	mux.HandleFunc("POST /volumes/{slot}/prune", s.requireAuth(s.volumePrune))
	mux.HandleFunc("GET /containers", s.requireAuth(s.containersPage))
	mux.HandleFunc("GET /containers/{slot}/{id}", s.requireAuth(s.containerPage))
	mux.HandleFunc("GET /containers/{slot}/{id}/stats", s.requireAuth(s.containerStats))
	mux.HandleFunc("POST /containers/{slot}/{id}/action/{action}", s.requireAuth(s.containerAction))
	mux.HandleFunc("GET /containers/{slot}/{id}/remove", s.requireAuth(s.containerRemovePage))
	mux.HandleFunc("POST /containers/{slot}/{id}/remove", s.requireAuth(s.containerRemove))
	mux.HandleFunc("GET /containers/{slot}/{id}/logs/ws", s.requireAuth(s.containerLogsSocket))
	mux.HandleFunc("GET /containers/{slot}/{id}/shell/ws", s.requireAuth(s.shellSocket))
	mux.HandleFunc("GET /self/updating", s.requireAuth(s.selfUpdatingPage))
	mux.HandleFunc("GET /self/last-update", s.requireAuth(s.lastUpdatePage))
	mux.HandleFunc("GET /self/log", s.requireAuth(s.lastUpdateLog))
	mux.HandleFunc("GET /settings", s.requireAuth(s.settingsPage))
	mux.HandleFunc("POST /settings", s.requireAuth(s.settingsSave))
	mux.HandleFunc("POST /settings/test", s.requireAuth(s.engineTest))
	mux.HandleFunc("POST /settings/password", s.requireAuth(s.passwordSave))
	mux.HandleFunc("POST /settings/logout-all", s.requireAuth(s.logoutAll))

	// Outermost first: headers, cross-origin refusal, then the setup gate.
	var h http.Handler = mux
	h = s.setupGate(h)
	cop := http.NewCrossOriginProtection()
	for _, o := range s.cfg.Origins {
		// Checked by ParseOrigins already, so this can't fail.
		_ = cop.AddTrustedOrigin(o)
	}
	h = cop.Handler(h)
	h = securityHeaders(h)
	return h
}

func staticHandler(fsys fs.FS) http.Handler {
	fh := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Assets change with every release, and the binary is the only
		// source, so a short cache is plenty.
		w.Header().Set("Cache-Control", "public, max-age=300")
		fh.ServeHTTP(w, r)
	})
}

type nonceKey struct{}

// nonceFrom returns the per-request CSP nonce.
func nonceFrom(r *http.Request) string {
	n, _ := r.Context().Value(nonceKey{}).(string)
	return n
}

// securityHeaders sets a strict CSP: no inline script, no framing, and no
// inline style except <style> elements carrying this response's nonce,
// which is how CodeMirror injects its base styles.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := b64.EncodeToString(randomBytes(16))
		r = r.WithContext(context.WithValue(r.Context(), nonceKey{}, nonce))
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'nonce-"+nonce+"'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// setupGate sends everything to /setup until a password exists, and keeps
// /setup closed afterwards.
func (s *Server) setupGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		setUp := s.setUp
		s.mu.RUnlock()
		p := r.URL.Path
		open := p == "/healthz" || len(p) >= 8 && p[:8] == "/static/"
		switch {
		case open:
		case !setUp && p != "/setup":
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		case setUp && p == "/setup":
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sessionID returns the ID of a valid session cookie.
func (s *Server) sessionID(r *http.Request) ([]byte, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, false
	}
	s.mu.RLock()
	secret := s.secret
	s.mu.RUnlock()
	id, ok := verifySession(secret, c.Value, s.now())
	if !ok {
		return nil, false
	}
	s.mu.RLock()
	_, gone := s.revoked[hex.EncodeToString(id)]
	s.mu.RUnlock()
	return id, !gone
}

func (s *Server) authed(r *http.Request) bool {
	_, ok := s.sessionID(r)
	return ok
}

// csrfToken returns the token forms on this page must send back: the
// session's token when logged in, otherwise the pre-auth cookie's.
func (s *Server) csrfToken(r *http.Request) string {
	s.mu.RLock()
	secret := s.secret
	s.mu.RUnlock()
	if id, ok := s.sessionID(r); ok {
		return csrfFor(secret, "session", id)
	}
	if c, err := r.Cookie(preauthCookie); err == nil {
		if raw, err := b64.DecodeString(c.Value); err == nil && len(raw) == 16 {
			return csrfFor(secret, "pre", raw)
		}
	}
	return ""
}

// checkCSRF compares the token in the header (HTMX) or form field against
// the one this request should carry.
func (s *Server) checkCSRF(r *http.Request) bool {
	want := s.csrfToken(r)
	got := r.Header.Get(csrfHeader)
	if got == "" {
		got = r.PostFormValue(csrfField)
	}
	return tokenEqual(want, got)
}

// ensurePreauth gives a logged-out browser a pre-auth cookie so the login
// and setup forms can carry a CSRF token. The cookie is also added to r so
// the page rendered in this same request sees it.
func (s *Server) ensurePreauth(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(preauthCookie); err == nil {
		if raw, err := b64.DecodeString(c.Value); err == nil && len(raw) == 16 {
			return
		}
	}
	c := &http.Cookie{
		Name: preauthCookie, Value: b64.EncodeToString(randomBytes(16)), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r, s.cfg.TrustedProxies),
	}
	http.SetCookie(w, c)
	r.AddCookie(c)
}

// requireAuth sends logged-out requests to /login and rejects state-changing
// requests without a valid CSRF token.
func (s *Server) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				http.Error(w, "not logged in", http.StatusUnauthorized)
				return
			}
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// Before the CSRF check, which is what parses the body.
			r.Body = http.MaxBytesReader(w, r.Body, maxAuthedBody)
			// A form post carries its token in the body, so the body is
			// read here. HTMX sends it as a header and the handler reads
			// the body itself, under any lower cap it sets.
			if r.Header.Get(csrfHeader) == "" {
				var tooBig *http.MaxBytesError
				if err := r.ParseForm(); errors.As(err, &tooBig) {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
					return
				}
			}
			if !s.checkCSRF(r) {
				http.Error(w, "missing or stale CSRF token, reload the page", http.StatusForbidden)
				return
			}
		}
		h(w, r)
	}
}

// maxAuthedBody caps every logged-in post. The biggest legitimate one is a
// compose file and its .env, a few hundred KiB at most. Without a cap, Go
// spools a multipart body of any size to temporary files.
const maxAuthedBody = 16 << 20

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	secret := s.secret
	s.mu.RUnlock()
	v, _ := newSession(secret, s.now())
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: v, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r, s.cfg.TrustedProxies),
	})
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// rotateSecret replaces the session secret, which ends every session,
// open websockets included.
func (s *Server) rotateSecret(ctx context.Context) error {
	secret := randomBytes(32)
	if err := s.store.Set(ctx, store.KeySessionSecret, hex.EncodeToString(secret)); err != nil {
		return err
	}
	s.mu.Lock()
	s.secret = secret
	s.revoked = map[string]time.Time{}
	s.mu.Unlock()
	// No cookie signed with the old secret verifies any more, so the
	// revoked list has nothing left to stop.
	if err := s.store.SetRevokedSessions(ctx, nil, s.now()); err != nil {
		s.log.Warn("clear revoked sessions", "err", err)
	}
	s.closeSockets(func(liveSocket) bool { return true })
	return nil
}

// revokeSession ends one session: a copy of its cookie stops working, and
// its open websockets close.
func (s *Server) revokeSession(ctx context.Context, r *http.Request) error {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	id, ok := s.sessionID(r)
	if !ok {
		return nil
	}
	key, exp := hex.EncodeToString(id), sessionExpires(c.Value)
	s.mu.Lock()
	next := make(map[string]time.Time, len(s.revoked)+1)
	for k, v := range s.revoked {
		next[k] = v
	}
	next[key] = exp
	err = s.store.SetRevokedSessions(ctx, next, s.now())
	if err == nil {
		s.revoked = next
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.closeSockets(func(ls liveSocket) bool { return ls.session == key })
	return nil
}

func constantEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// limiterKey is the client address the login limiter counts against. IPv6
// clients are counted per /64: one host normally owns a whole /64 and can
// pick a fresh address for every request, which would make a per-address
// limit meaningless.
func (s *Server) limiterKey(r *http.Request) string {
	a, _ := clientAddr(r, s.cfg.TrustedProxies)
	if !a.IsValid() {
		return r.RemoteAddr
	}
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}
