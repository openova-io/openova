// Command fingate-portal serves the developer portal of the open-banking interface: the
// catalogue of the profile's documents, the onboarding form, the status of the developer's own
// requests and the trial console.
//
// Usage:
//
//	fingate-portal (--database-url-file <file> | --database-dir <folder>) --profile-dir <folder>
//	    --issuer <https address> --jwks-url <https address> [--issuer-ca-file <ca.crt>]
//	    [--client-id fingate-portal] [--trial-url <https address>] [--listen :8081] [--health-listen :8080]
//
// The database address is read from a file as a secrets agent mounts it, never from a flag or
// an environment variable. --profile-dir is the folder of the one profile the installation
// serves; its documents are the catalogue and the source of every trial request. --issuer is the
// open-banking realm's issuer, --jwks-url the address of its key set and --client-id the realm's
// public client the screens sign in with: a request to the interface carries an access token of
// that realm, signed with the profile's algorithm, naming the client id as audience, whose user
// holds the realm role partner-developer. The portal never calls the realm's admin interface.
//
// One submitted form is one row of the table onboarding_request and nothing else: the
// definitions stay the only source of partners. The portal reads the status of an approved
// request from the registrar's tables. Its own migrations are applied at start.
//
// The portal listens with plain HTTP behind the gateway. The health listener answers GET /healthz
// with 200 while the program runs, and GET /readyz with 200 while the database answers.
//
// Exit codes: 0 stopped by a signal; 1 a listener failed while it served; 2 it could not start (a
// wrong flag, a file that cannot be read, an address that cannot be listened on, a database that
// cannot be reached or migrated).
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/portal"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/token"
	"github.com/openova-io/openova/products/fingate/ui"
)

const stopGrace = 10 * time.Second

// database is the portal's table, and the relay's delivery log the bank-admin screens replay.
type database interface {
	portal.Requests
	portal.Decisions
	portal.Deliveries
	Ping(ctx context.Context) error
	Close()
}

// deps are what run takes from outside. A nil field takes the real one.
type deps struct {
	openStore func(ctx context.Context, url string) (database, error) // nil: portal.Open
	listening func(api, health net.Addr)                              // called when the addresses are bound
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, deps{}))
}

// readPool reads a PEM bundle that must hold at least one certificate.
func readPool(file string) (*x509.CertPool, error) {
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		return nil, fmt.Errorf("%s holds no PEM certificate", file)
	}
	return pool, nil
}

func httpsAddress(flagName, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("--%s %q is not an https address", flagName, value)
	}
	return nil
}

func run(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fset := flag.NewFlagSet("fingate-portal", flag.ContinueOnError)
	fset.SetOutput(stderr)
	listen := fset.String("listen", ":8081", "the address of the portal, plain HTTP behind the gateway")
	healthListen := fset.String("health-listen", ":8080", "the address of /healthz and /readyz, plain HTTP")
	dbFile := fset.String("database-url-file", "", "the file that holds the PostgreSQL connection address; this or --database-dir is required")
	dbDir := fset.String("database-dir", "", "the folder of a binding of contract postgres v1, one file per key; this or --database-url-file is required")
	profileDir := fset.String("profile-dir", "", "the folder of the profile the installation serves; required")
	issuer := fset.String("issuer", "", "the open-banking realm's issuer, an https address; required")
	jwksURL := fset.String("jwks-url", "", "the https address of the realm's key set; required")
	issuerCAFile := fset.String("issuer-ca-file", "", "the PEM file of the authorities trusted for --jwks-url; default the system's")
	clientID := fset.String("client-id", "fingate-portal", "the realm's public client the screens sign in with; tokens must name it as audience")
	trialURL := fset.String("trial-url", "", "the https address the trial console sends requests to; default none")
	platformURL := fset.String("platform-url", "", "the https address of the platform console, whose Application route the portal passes the bank-admin screens' reads and commits to; default none: the screens are off")
	sovereign := fset.String("sovereign", "", "the Sovereign of the bp-fingate Application; required with --platform-url")
	application := fset.String("application", "", "the bp-fingate Application whose parameters hold the partners; required with --platform-url")
	namespace := fset.String("namespace", "", "the namespace of the bp-fingate Application; required with --platform-url")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) { _, _ = fmt.Fprintf(stderr, "fingate-portal: "+format+"\n", a...) }
	usage := func(err error) int { logf("%v", err); return 2 }
	if fset.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fset.Arg(0)))
	}
	var missing []string
	for _, f := range []struct{ name, value string }{{"database-url-file or --database-dir", *dbFile + *dbDir},
		{"profile-dir", *profileDir}, {"issuer", *issuer}, {"jwks-url", *jwksURL}, {"client-id", *clientID}} {
		if f.value == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	admin := []string{*platformURL, *sovereign, *application, *namespace}
	if slices.Contains(admin, "") && slices.ContainsFunc(admin, func(v string) bool { return v != "" }) {
		missing = append(missing, "--platform-url, --sovereign, --application and --namespace together")
	}
	if len(missing) > 0 {
		return usage(fmt.Errorf("required: %s", strings.Join(missing, ", ")))
	}
	checks := []struct{ name, value string }{{"issuer", *issuer}, {"jwks-url", *jwksURL}}
	if *trialURL != "" {
		checks = append(checks, struct{ name, value string }{"trial-url", *trialURL})
	}
	if *platformURL != "" {
		checks = append(checks, struct{ name, value string }{"platform-url", *platformURL})
	}
	for _, f := range checks {
		if err := httpsAddress(f.name, f.value); err != nil {
			return usage(err)
		}
	}
	jwksClient := &http.Client{Timeout: 10 * time.Second}
	if *issuerCAFile != "" {
		roots, err := readPool(*issuerCAFile)
		if err != nil {
			return usage(err)
		}
		jwksClient.Transport = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	}
	dir := filepath.Clean(*profileDir)
	prof, err := profile.LoadDir(dir)
	if err != nil {
		return usage(fmt.Errorf("profile %s: %w", dir, err))
	}
	catalogue, err := portal.NewCatalogue(prof, os.DirFS(dir))
	if err != nil {
		return usage(err)
	}
	checker, err := token.New(token.Config{Profile: prof, Issuer: *issuer, Audience: *clientID,
		Keys: token.HTTPKeySource(jwksClient, *jwksURL)})
	if err != nil {
		return usage(err)
	}
	screens, err := fs.Sub(ui.Web, "web")
	if err != nil {
		return usage(err)
	}
	dbURL, err := store.Address(*dbFile, *dbDir, "fingate-portal")
	if err != nil {
		return usage(err)
	}

	apiLis, err := net.Listen("tcp", *listen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = apiLis.Close() }()
	healthLis, err := net.Listen("tcp", *healthListen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = healthLis.Close() }()
	if d.listening != nil {
		d.listening(apiLis.Addr(), healthLis.Addr())
	}

	openStore := d.openStore
	if openStore == nil {
		openStore = func(ctx context.Context, url string) (database, error) { return portal.Open(ctx, url, nil) }
	}
	db, err := openStore(ctx, dbURL)
	if err != nil {
		return usage(fmt.Errorf("the database: %w", err))
	}
	defer db.Close()

	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		pctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if db.Ping(pctx) != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	errorLog := log.New(stderr, "fingate-portal: ", 0)
	healthSrv := &http.Server{Handler: health, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errorLog}
	apiSrv := &http.Server{ReadHeaderTimeout: 10 * time.Second, ErrorLog: errorLog,
		Handler: portal.Handler(portal.Config{Catalogue: catalogue, Requests: db, Verifier: checker, Issuer: *issuer,
			ClientID: *clientID, TrialURL: *trialURL, UI: screens,
			Admin: portal.AdminConfig{PlatformURL: *platformURL, Sovereign: *sovereign, Application: *application,
				Namespace: *namespace, Decisions: db, Deliveries: db}})}
	served := make(chan error, 2)
	go func() { served <- healthSrv.Serve(healthLis) }()
	go func() { served <- apiSrv.Serve(apiLis) }()
	defer func() { _ = healthSrv.Close(); _ = apiSrv.Close() }()
	logf("serving the portal of profile %s on %s; health on %s", prof.ID, apiLis.Addr(), healthLis.Addr())
	select {
	case err := <-served:
		logf("%v", err)
		return 1
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), stopGrace)
	defer cancel()
	_ = apiSrv.Shutdown(sctx)
	_ = healthSrv.Shutdown(sctx)
	logf("stopped")
	return 0
}
