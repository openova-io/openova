// Command fingate-relay pushes the event notifications of the outbox to the partners. The resource
// server records a delivery in the outbox for each event of a partner's subscription that names a
// callback address; the relay claims the due deliveries, signs each event as a security event
// token and posts it to the partner.
//
// Usage:
//
//	fingate-relay (--database-url-file <file> | --database-dir <folder>)
//	    --openbao-url <https address, or http to a .svc Service> --openbao-token-file <file>
//	    --signing-key <transit key> --signing-key-version <n> --signing-kid <kid> --signing-issuer <iss>
//	    --financial-id <id> --api-base <https address>
//	    [--openbao-ca-file <ca.crt>] [--openbao-role fingate-relay]
//	    [--interval 5s] [--batch 10] [--lease 15m] [--health-listen :8080]
//
// The relay claims at most --batch due deliveries for --lease at a time. It signs each event with
// version --signing-key-version of the transit key --signing-key of OpenBao, so the private key
// never leaves OpenBao; the token carries the kid --signing-kid and the iss --signing-issuer, and
// its subject is the address of the resource under --api-base, the https address of the api with
// its base path, the same the poll of the events document links to. The relay signs in to OpenBao
// with the service-account token of --openbao-token-file, read on every sign-in. It posts the
// token to the callback address followed by /event-notifications with the header
// x-fapi-financial-id --financial-id. An answer 2xx ends the delivery; any other answer, and a
// failure to connect, is retried after a growing wait, and the sixth failure is final. The
// callback address is checked again before each push: https to a public host name, never a
// private address, and no redirect is followed.
//
// Several relays may run at once: the database holds each claim for the lease, and the lease must
// be longer than a whole batch takes, so that no second relay claims a delivery that is still
// being pushed. After a full batch the relay claims again at once; otherwise it waits --interval.
// The migrations are applied at start, as by the resource server.
//
// On a signal the relay finishes the delivery in hand, writes its outcome, starts no other and
// stops.
//
// The health listener answers GET /healthz with 200 while the program runs, and GET /readyz with
// 200 only while the relay runs and the database answers, 503 otherwise.
//
// Exit codes: 0 stopped by a signal; 1 the health listener failed; 2 it could not start (a wrong
// flag, a file that cannot be read, an address that cannot be listened on, a database that cannot
// be reached or migrated) or the relay refused to run.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/outbox"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// openbaoTimeout bounds one call to OpenBao, the sign-in included.
const openbaoTimeout = 30 * time.Second

// longestDelivery is the longest one delivery takes: a sign-in and a signature at OpenBao, then
// the push.
const longestDelivery = 2*openbaoTimeout + outbox.PushTimeout

// database is the outbox of the resource server's database.
type database interface {
	store.Outbox
	Ping(ctx context.Context) error
	Close()
}

// deps are what run takes from outside. A nil field takes the real one.
type deps struct {
	openStore func(ctx context.Context, url string) (database, error) // nil: store.OpenPostgres
	client    *http.Client                                            // nil: outbox.NewClient
	now       func() time.Time                                        // nil: time.Now
	wait      func(ctx context.Context, d time.Duration) error        // nil: a timer
	listening func(health net.Addr)                                   // called when the address is bound
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, deps{}))
}

// sleep waits d, or until ctx ends, which it returns.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// absent reports whether v is nil, a nil value in an interface included.
func absent(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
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

// httpsClient is the client of OpenBao, trusting the authorities of caFile, or the system's when
// it is empty.
func httpsClient(caFile string) (*http.Client, error) {
	c := &http.Client{Timeout: openbaoTimeout}
	if caFile != "" {
		roots, err := readPool(caFile)
		if err != nil {
			return nil, err
		}
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	}
	return c, nil
}

// openbaoAddress returns why value is not an address of OpenBao, or nil: https anywhere, or plain
// http to a Service of the cluster, with no path.
func openbaoAddress(flagName, value string) error {
	u, err := url.Parse(value)
	switch {
	case err != nil:
		return fmt.Errorf("--%s %q is not an address: %v", flagName, value, err)
	case u.Hostname() == "":
		return fmt.Errorf("--%s %q has no host", flagName, value)
	case strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("--%s %q has a path; give the address of OpenBao alone", flagName, value)
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && (strings.HasSuffix(u.Hostname(), ".svc") || strings.HasSuffix(u.Hostname(), ".svc.cluster.local")):
		return nil
	case u.Scheme == "http":
		return fmt.Errorf("--%s %q is plain http to %s, which is not a Service of the cluster (.svc or .svc.cluster.local); use https", flagName, value, u.Hostname())
	}
	return fmt.Errorf("--%s %q is neither https nor http to a Service of the cluster", flagName, value)
}

// httpsAddress returns why value is not an https address with a host, or nil.
func httpsAddress(flagName, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("--%s %q is not an https address", flagName, value)
	}
	return nil
}

func run(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("fingate-relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	healthListen := fs.String("health-listen", ":8080", "the address of /healthz and /readyz, plain HTTP")
	dbFile := fs.String("database-url-file", "", "the file that holds the PostgreSQL connection address; this or --database-dir is required")
	dbDir := fs.String("database-dir", "", "the folder of a binding of contract postgres v1, one file per key; this or --database-url-file is required")
	openbaoURL := fs.String("openbao-url", "", "the address of OpenBao: https, or plain http to a Service of the cluster (.svc, .svc.cluster.local); required")
	openbaoCA := fs.String("openbao-ca-file", "", "the PEM file of the authorities trusted for --openbao-url; default the system's")
	openbaoRole := fs.String("openbao-role", "fingate-relay", "the Kubernetes sign-in role of OpenBao")
	tokenFile := fs.String("openbao-token-file", "", "the projected service-account token OpenBao accepts; required")
	signingKey := fs.String("signing-key", "", "the transit key of OpenBao that signs the tokens; required")
	signingVersion := fs.Int("signing-key-version", 0, "the version of --signing-key that signs; required")
	signingKid := fs.String("signing-kid", "", "the kid of the signing key in the bank's published key set; required")
	signingIssuer := fs.String("signing-issuer", "", "the iss of the tokens, the bank; required")
	financialID := fs.String("financial-id", "", "the x-fapi-financial-id sent with every push; required")
	apiBase := fs.String("api-base", "", "the https address of the api with its base path, the resource addresses' prefix; required")
	interval := fs.Duration("interval", 5*time.Second, "the wait before the next claim after a batch that was not full")
	batch := fs.Int("batch", 10, "the most deliveries one claim takes")
	lease := fs.Duration("lease", 15*time.Minute, "how long a claim is held; longer than a whole batch takes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) { _, _ = fmt.Fprintf(stderr, "fingate-relay: "+format+"\n", a...) }
	usage := func(err error) int { logf("%v", err); return 2 }
	if fs.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	version := ""
	if *signingVersion != 0 {
		version = fmt.Sprint(*signingVersion)
	}
	var missing []string
	for _, f := range []struct{ name, value string }{{"database-url-file or --database-dir", *dbFile + *dbDir},
		{"openbao-url", *openbaoURL}, {"openbao-token-file", *tokenFile}, {"signing-key", *signingKey},
		{"signing-key-version", version}, {"signing-kid", *signingKid}, {"signing-issuer", *signingIssuer},
		{"financial-id", *financialID}, {"api-base", *apiBase}} {
		if f.value == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	if len(missing) > 0 {
		return usage(fmt.Errorf("required: %s", strings.Join(missing, ", ")))
	}
	if *openbaoRole == "" {
		return usage(fmt.Errorf("--openbao-role is empty"))
	}
	switch {
	case *signingVersion < 0:
		return usage(fmt.Errorf("--signing-key-version %d is not a positive version", *signingVersion))
	case *interval <= 0:
		return usage(fmt.Errorf("--interval %s is not a positive time", *interval))
	case *batch <= 0:
		return usage(fmt.Errorf("--batch %d is not a positive number", *batch))
	case *lease <= 0:
		return usage(fmt.Errorf("--lease %s is not a positive time", *lease))
	case int64(*batch) > int64((*lease-1)/longestDelivery):
		return usage(fmt.Errorf("--lease %s is not longer than a batch of %d deliveries of at most %s each: "+
			"a second relay would claim a delivery still being pushed and push it again", *lease, *batch, longestDelivery))
	}
	if err := openbaoAddress("openbao-url", *openbaoURL); err != nil {
		return usage(err)
	}
	if err := httpsAddress("api-base", *apiBase); err != nil {
		return usage(err)
	}
	if _, err := os.Stat(*tokenFile); err != nil {
		return usage(err)
	}
	openbaoHTTP, err := httpsClient(*openbaoCA)
	if err != nil {
		return usage(err)
	}
	dbURL, err := store.Address(*dbFile, *dbDir, "fingate-relay")
	if err != nil {
		return usage(err)
	}

	healthLis, err := net.Listen("tcp", *healthListen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = healthLis.Close() }()
	if d.listening != nil {
		d.listening(healthLis.Addr())
	}
	openStore, client, now, wait := d.openStore, d.client, d.now, d.wait
	if openStore == nil {
		openStore = func(ctx context.Context, url string) (database, error) { return store.OpenPostgres(ctx, url, nil) }
	}
	if client == nil {
		client = outbox.NewClient()
	}
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = sleep
	}
	db, err := openStore(ctx, dbURL)
	if err != nil {
		return usage(fmt.Errorf("the database: %w", err))
	}
	if absent(db) {
		return usage(fmt.Errorf("the database: the store opened is nil"))
	}
	defer db.Close()

	signer := &jws.Transit{
		Caller: &registrar.OpenBao{URL: strings.TrimSuffix(*openbaoURL, "/"), Role: *openbaoRole, TokenFile: *tokenFile,
			HTTP: openbaoHTTP, Now: now},
		Key: *signingKey, Version: *signingVersion, Kid: *signingKid,
	}
	relay := &outbox.Relay{
		Store: db, Signer: signer, Client: client, Now: now, Wait: wait, Log: func(err error) { logf("%v", err) },
		Issuer: *signingIssuer, FinancialID: *financialID, Base: *apiBase,
		Interval: *interval, Batch: *batch, Lease: *lease,
	}

	var ready atomic.Bool
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		pctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if !ready.Load() || db.Ping(pctx) != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	healthSrv := &http.Server{Handler: health, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(stderr, "fingate-relay: ", 0)}
	served := make(chan error, 1)
	go func() { served <- healthSrv.Serve(healthLis) }()
	defer func() { _ = healthSrv.Close() }()

	// The delivery in hand runs on a context no signal ends, so its push and its outcome finish;
	// the signal only stops the relay from claiming or starting another.
	stop, stopRelay := context.WithCancel(ctx)
	defer stopRelay()
	done := make(chan error, 1)
	go func() { done <- relay.Serve(context.WithoutCancel(ctx), stop) }()
	ready.Store(true)
	logf("pushing the event notifications signed with key %s version %d; health on %s", *signingKey, *signingVersion, healthLis.Addr())

	select {
	case err := <-served:
		ready.Store(false)
		stopRelay()
		<-done
		logf("the health listener: %v", err)
		return 1
	case err := <-done:
		ready.Store(false)
		if err != nil {
			logf("%v", err)
			return 2
		}
		logf("stopped")
		return 0
	case <-ctx.Done():
		ready.Store(false)
		logf("stopping after the delivery in hand")
		if err := <-done; err != nil {
			logf("%v", err)
		}
		logf("stopped")
		return 0
	}
}
