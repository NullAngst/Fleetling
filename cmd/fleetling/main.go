// Command fleetling runs the Fleetling web app.
//
//	fleetling              serve the web UI (default)
//	fleetling healthcheck  exit 0 if the local server answers /healthz
//	fleetling updater      update or restart Fleetling's own stack (run as a helper container)
//	fleetling version      print the version
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	fleetling "github.com/NullAngst/Fleetling"
	"github.com/NullAngst/Fleetling/internal/certs"
	"github.com/NullAngst/Fleetling/internal/compose"
	"github.com/NullAngst/Fleetling/internal/engine"
	"github.com/NullAngst/Fleetling/internal/server"
	"github.com/NullAngst/Fleetling/internal/store"
	"github.com/NullAngst/Fleetling/internal/updater"
)

// version comes from the VERSION file at the top of the repository.
var version = fleetling.Version()

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			// fleetling version --next prints the version the next release
			// takes, by the numbering in version.go.
			if len(os.Args) > 2 && os.Args[2] == "--next" {
				v, err := fleetling.Parse(version)
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
				fmt.Println(v.Next())
				return
			}
			fmt.Println(version)
			return
		case "healthcheck":
			os.Exit(healthcheck())
		case "ifaces":
			// Run in a throwaway --network host container, so /sys/class/net
			// is the host's. That is how the networks page fills its parent
			// interface list.
			os.Exit(ifaces())
		case "unitcheck":
			// Run in a throwaway container with the host's
			// /etc/systemd/system mounted read-only at /host/systemd.
			os.Exit(unitcheck(os.Args[2:]))
		case "updater":
			os.Exit(runUpdater(os.Args[2:]))
		case "serve":
		default:
			fmt.Fprintf(os.Stderr, "usage: fleetling [serve|healthcheck|ifaces|unitcheck|updater|version]\n")
			os.Exit(2)
		}
	}
	if err := serve(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func listenAddr() string { return env("FLEETLING_ADDR", ":8420") }

// tlsEnabled is on unless FLEETLING_TLS=off. Plain HTTP is for running
// behind a reverse proxy on the same host, bound to 127.0.0.1.
func tlsEnabled() bool {
	switch strings.ToLower(os.Getenv("FLEETLING_TLS")) {
	case "off", "false", "0", "no":
		return false
	}
	return true
}

func serve() error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)

	root := env("FLEETLING_ROOT", "/opt")
	dataDir := env("FLEETLING_DATA", filepath.Join(root, "fleetling", "data"))
	proxies, err := server.ParseTrustedProxies(os.Getenv("FLEETLING_TRUSTED_PROXIES"))
	if err != nil {
		return err
	}
	origins, err := server.ParseOrigins(os.Getenv("FLEETLING_ORIGINS"))
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, filepath.Join(dataDir, "fleetling.db"))
	if err != nil {
		return fmt.Errorf("open settings database in %s: %w", dataDir, err)
	}
	defer st.Close()

	srv, err := server.New(ctx, server.Config{
		DefaultRoot:    root,
		DataDir:        dataDir,
		Version:        version,
		TrustedProxies: proxies,
		Origins:        origins,
		Logger:         log,
	}, st)
	if err != nil {
		return err
	}
	if tok := srv.SetupToken(); tok != "" {
		log.Warn("first run: open /setup in a browser and enter this setup token", "token", tok)
	}

	hs := &http.Server{
		Addr:              listenAddr(),
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: logs, shells and job output stream for as long
		// as the browser keeps them open.
	}
	if tlsEnabled() {
		res, err := certs.Setup(certs.Options{
			Dir:      filepath.Join(dataDir, "tls"),
			CertFile: os.Getenv("FLEETLING_TLS_CERT"),
			KeyFile:  os.Getenv("FLEETLING_TLS_KEY"),
			Hosts:    strings.Split(os.Getenv("FLEETLING_TLS_HOSTS"), ","),
			Renewed: func(leaf *x509.Certificate, err error) {
				if err != nil {
					log.Error("could not renew the self-signed certificate; trying again in an hour", "err", err)
					return
				}
				log.Info("renewed the self-signed certificate", "sha256", certs.Fingerprint(leaf), "expires", leaf.NotAfter.Format("2006-01-02"))
			},
		})
		if err != nil {
			return err
		}
		hs.TLSConfig = res.Config
		kind := "your certificate"
		if res.SelfSigned {
			kind = "self-signed certificate"
			if res.Generated {
				kind = "new self-signed certificate"
			}
		}
		// Compare this with what the browser shows before accepting it.
		log.Info("TLS on with "+kind, "sha256", res.Fingerprint, "names", strings.Join(res.Names, ","), "expires", res.NotAfter.Format("2006-01-02"))
	} else {
		log.Warn("TLS is off (FLEETLING_TLS=off); only do this behind a reverse proxy on the same host")
	}

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", hs.Addr, "tls", hs.TLSConfig != nil, "version", version, "root", root, "data", dataDir)
		if hs.TLSConfig != nil {
			errc <- hs.ListenAndServeTLS("", "")
		} else {
			errc <- hs.ListenAndServe()
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// Docker kills the container 10 seconds after asking it to stop.
	shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutCtx); err != nil {
		log.Warn("some requests were cut off", "err", err)
	}
	// Running actions got their stop signal when ctx ended. Their result
	// has to reach the action log before the database closes.
	if err := srv.Drain(shutCtx); err != nil {
		log.Warn("some actions were cut off", "err", err)
	}
	return nil
}

// healthAddr is where this process answers. FLEETLING_ADDR can name one
// address, 192.168.1.10:8420 for example, and then nothing listens on
// loopback.
func healthAddr(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// healthcheck is what the image's HEALTHCHECK runs, so the image needs no
// curl or wget.
func healthcheck() int {
	addr, err := healthAddr(listenAddr())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	scheme := "http"
	c := http.Client{Timeout: 3 * time.Second}
	if tlsEnabled() {
		// Our own process on this machine: the certificate is self-signed, and
		// there is nothing to verify it against.
		scheme = "https"
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
	}
	resp, err := c.Get(scheme + "://" + addr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "status", resp.Status)
		return 1
	}
	return 0
}

func ifaces() int {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, e := range entries {
		fmt.Println(e.Name())
	}
	return 0
}

// runUpdater is the helper container's entry point. The server starts it
// with the engine socket and the root mounted at their real paths, and
// with FLEETLING_ROOT, FLEETLING_DATA and DOCKER_HOST set.
func runUpdater(args []string) int {
	fs := flag.NewFlagSet("updater", flag.ContinueOnError)
	dir := fs.String("dir", "", "the stack folder to update, directly under the root")
	mode := fs.String("mode", updater.ModeUpdate, "update or restart")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root := env("FLEETLING_ROOT", "/opt")
	clean, err := updater.ValidateDir(root, *dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fleetling updater:", err)
		return 2
	}
	data := env("FLEETLING_DATA", filepath.Join(clean, "data"))
	host := env("DOCKER_HOST", "unix:///var/run/docker.sock")
	e, err := engine.New(host)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fleetling updater:", err)
		return 1
	}
	defer e.Close()
	// The whole run, health wait and rollback included, gets 30 minutes.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	err = updater.Run(ctx, updater.Config{
		Root: root, Dir: clean, LogPath: filepath.Join(data, updater.LogFile), Mode: *mode,
		Host: host, Runner: compose.Runner{}, Engine: e, Out: os.Stderr,
	})
	if err != nil {
		return 1
	}
	return 0
}

var unitName = regexp.MustCompile(`^[A-Za-z0-9@._-]+\.service$`)

func unitcheck(args []string) int {
	if len(args) != 1 || !unitName.MatchString(args[0]) {
		fmt.Fprintln(os.Stderr, "usage: fleetling unitcheck <name>.service")
		return 2
	}
	if server.UnitEnabled("/host/systemd", args[0]) {
		fmt.Println("enabled")
	} else {
		fmt.Println("missing")
	}
	return 0
}
