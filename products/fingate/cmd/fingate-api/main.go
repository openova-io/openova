// Command fingate-api is the resource server of the open-banking product. It serves every
// operation of the profile's documents behind the token rules, over mutual TLS: a caller that
// presents no client certificate, or one that no authority of --client-ca-file issued, is refused
// in the handshake. --client-ca-file holds only the partner intermediate of OpenBao's pki-partner/
// mount; a bundle with a root or any other authority is refused at start. A partner certificate is
// honoured only while an active row of the client registrar's table, in the same database, holds
// its thumbprint (rule T7). The consents are kept in PostgreSQL, whose migrations it applies at start.
// The definitions of the installation are read from a ConfigMap of its own namespace through an
// informer, so a change of a partner's state takes effect on the next call. Core banking is
// reached only through the ledger port, over gRPC and TLS, at the target the definitions name.
//
// Usage:
//
//	fingate-api --cert-file <tls.crt> --key-file <tls.key> --client-ca-file <ca.crt>
//	    (--database-url-file <file> | --database-dir <folder>) --namespace <namespace> --profiles-dir <folder>
//	    --issuer <https address> --jwks-url <https address> [--issuer-ca-file <ca.crt>]
//	    [--ledger-ca-file <ca.crt>] [--definitions-configmap fingate-definitions]
//	    [--listen :8443] [--authz-listen :8081] [--health-listen :8080]
//	    [--openbao-url <https address, or http to a .svc Service> --openbao-token-file <file>
//	     --signing-key <transit key> --signing-key-version <n> --signing-kid <kid>
//	     --signing-issuer <iss> --trust-anchor <tan> [--openbao-ca-file <ca.crt>] [--openbao-role fingate-api]]
//
// The certificate, the key and the authority bundles are PEM files, as a certificate issuer
// mounts them. The server certificate and key are read again on the first handshake after either
// file changed. --database-url-file names a file that holds the PostgreSQL connection address,
// as a secrets agent mounts it; the address is never a flag or an environment variable.
// --database-dir, in place of it, names the folder of a binding of contract postgres v1, one file
// per key, from which the address is built (store.ConnString).
// --profiles-dir is the folder that holds one folder per profile; the profile named by the
// definitions is loaded from it. --issuer is the realm's issuer (rule T3), --jwks-url the address
// of its key set (rule T2); --issuer-ca-file, when given, holds the only authorities trusted for
// that address. --ledger-ca-file, when given, holds the only authorities trusted for the
// certificate of the ledger adapter; without it the system's authorities are trusted.
//
// The program waits for the first valid definitions, then builds the routes and the token check
// from the profile and the host they name, opens the connection to the ledger adapter at their
// ledger.target, and starts to serve. The adapter's certificate must carry the name
// ledger.serverName, or the host of the target when that is empty; the connection is made on the
// first call to the ledger. The profile, the host and the ledger are read once: a later version of
// the definitions that changes one of them is refused, and a restart applies it. TLS 1.2 is
// limited to the cipher suites that FAPI 1.0 Advanced permits and Go implements; TLS 1.3 is
// allowed.
//
// The listener of --authz-listen, apart from the resource server's, serves the internal
// authorisation API of package authz: the address that Keycloak's consent step dials to read a
// consent and name its customer. It serves TLS with the same server
// certificate and the same cipher suites, and asks no client certificate: the caller proves itself
// by the consent step's own token, and any other token, the resource server's included, is
// refused with 401. The resource server's listener in turn refuses the consent step's token.
//
// The payment operations, the domestic payments and the variable recurring payments, keep their
// idempotency keys and payments in the same database; the event operations, the subscriptions
// and the poll of the events document, are served from its outbox. Both sign their answers with
// version --signing-key-version of the transit key --signing-key of OpenBao, so the private key
// never leaves OpenBao; the signatures carry the kid --signing-kid, the iss --signing-issuer and
// the tan --trust-anchor, and a partner's signature must carry that tan too. The program signs in
// to OpenBao with the role --openbao-role and the service-account token of --openbao-token-file,
// read on every sign-in. A partner's signature is checked against the key set at the jwksUri the
// definitions give its application.
// These settings are given all together or not at all: without them the payment and event
// operations answer 503, and with only some of them the program does not start. The relay,
// fingate-relay, pushes the events of the subscriptions that name a callback address.
//
// The health listener answers GET /healthz with 200 while the program runs, and GET /readyz with
// 200 only while the resource server serves and the database answers, 503 otherwise. The ledger
// is not part of readiness: while it cannot answer, an operation that reads it answers 500 and
// the consent operations keep working.
//
// Exit codes: 0 stopped by a signal; 1 a listener failed while it served; 2 it could not start
// (a wrong flag, a file that cannot be read, an address that cannot be listened on, a database
// that cannot be reached or migrated, a profile that cannot be loaded, a ledger target that
// cannot be used, only some of the settings of the payment and event operations).
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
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
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/fingate/internal/api"
	"github.com/openova-io/openova/products/fingate/internal/authz"
	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/ledgerclient"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

// stopGrace is how long a stop waits for calls in flight before it closes every connection.
const stopGrace = 10 * time.Second

// openbaoTimeout bounds one call to OpenBao, the sign-in included.
const openbaoTimeout = 30 * time.Second

// fapiSuites are the TLS 1.2 cipher suites of FAPI 1.0 Advanced, section 8.5, that Go implements.
var fapiSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}

// database is the consent store, the payments and the outbox the program serves from.
type database interface {
	store.Store
	store.Payments
	store.Outbox
	Ping(ctx context.Context) error
	Close()
}

// table is the client registrar's table, which decides whether a partner certificate is honoured.
type table interface {
	token.Table
	Close()
}

// deps are what run takes from outside. A nil field takes the real one.
type deps struct {
	kube      func() (kubernetes.Interface, error)                    // nil: the in-cluster client
	openStore func(ctx context.Context, url string) (database, error) // nil: store.OpenPostgres
	openTable func(ctx context.Context, url string) (table, error)    // nil: registrar.OpenTable
	listening func(api, authz, health net.Addr)                       // called when the three addresses are bound
	partners  *http.Client                                            // reads the partners' key sets; nil: the system's authorities
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, deps{}))
}

// keyPair serves a certificate and key from two files and reads them again when either changed.
type keyPair struct {
	certFile, keyFile string

	mu      sync.Mutex
	stamp   [2]time.Time
	current *tls.Certificate
}

func (k *keyPair) stamps() ([2]time.Time, error) {
	var s [2]time.Time
	for i, f := range []string{k.certFile, k.keyFile} {
		fi, err := os.Stat(f)
		if err != nil {
			return s, err
		}
		s[i] = fi.ModTime()
	}
	return s, nil
}

// load reads the files when they changed since the last read. When a changed pair cannot be
// read, the certificate read before stays in use.
func (k *keyPair) load() (*tls.Certificate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, err := k.stamps()
	if err == nil && k.current != nil && s == k.stamp {
		return k.current, nil
	}
	if err == nil {
		var c tls.Certificate
		if c, err = tls.LoadX509KeyPair(filepath.Clean(k.certFile), filepath.Clean(k.keyFile)); err == nil {
			k.current, k.stamp = &c, s
			return k.current, nil
		}
	}
	if k.current != nil {
		return k.current, nil
	}
	return nil, err
}

func (k *keyPair) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) { return k.load() }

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

// partnerAuthority ends the common name of the partner intermediate the OpenBao chart makes in
// every region, "<domain> <region> partner intermediate": the authority of pki-partner/, which
// signs partner client certificates only.
const partnerAuthority = " partner intermediate"

// readPartnerPool reads --client-ca-file, the authorities of partner client certificates. Only the
// partner intermediate of pki-partner/ is trusted for them: every certificate of the bundle must be
// an authority that some other authority signed and whose common name is that of a partner
// intermediate. A root, or the shared intermediate of pki/, would let a certificate signed for any
// other use through the handshake, so a bundle that holds one is refused.
func readPartnerPool(file string) (*x509.CertPool, error) {
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	for n := 0; ; n++ {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			if n == 0 {
				return nil, fmt.Errorf("%s holds no PEM certificate", file)
			}
			return pool, nil
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: certificate %d: %w", file, n+1, err)
		}
		switch {
		case !cert.IsCA:
			return nil, fmt.Errorf("%s: %q is not an authority", file, cert.Subject.CommonName)
		case bytes.Equal(cert.RawSubject, cert.RawIssuer):
			return nil, fmt.Errorf("%s: %q is a root: trust only the partner intermediate of pki-partner/", file, cert.Subject.CommonName)
		case !strings.HasSuffix(cert.Subject.CommonName, partnerAuthority):
			return nil, fmt.Errorf("%s: %q is not a partner intermediate: trust only the authority of pki-partner/", file, cert.Subject.CommonName)
		}
		pool.AddCert(cert)
	}
}

func httpsAddress(flagName, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("--%s %q is not an https address", flagName, value)
	}
	return nil
}

// eventFlags are the settings of the payment and event operations: all of them are given, the last
// two may be left to their defaults, or none is.
var eventFlags = []string{"openbao-url", "openbao-token-file", "signing-key", "signing-key-version", "signing-kid",
	"signing-issuer", "trust-anchor", "openbao-ca-file", "openbao-role"}

// eventSettings returns, as flags, the settings of the event operations that given holds.
func eventSettings(given map[string]bool) []string {
	var set []string
	for _, name := range eventFlags {
		if given[name] {
			set = append(set, "--"+name)
		}
	}
	return set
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

// pin accepts the first definitions and then only versions with the same profile, host and
// ledger: the routes, the token audience and the connection to the ledger adapter are built from
// them once, at start.
type pin struct {
	mu            sync.Mutex
	profile, host string
	ledger        definitions.Ledger
}

// ledgerText is a ledger in the form of the program's messages: the target, and the name its
// certificate must carry when the definitions give one.
func ledgerText(l definitions.Ledger) string {
	if l.ServerName == "" {
		return l.Target
	}
	return l.Target + " as " + l.ServerName
}

func (p *pin) accept(d *definitions.Definitions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.profile == "" {
		p.profile, p.host, p.ledger = d.Profile, d.Host, d.Ledger
		return nil
	}
	if d.Profile != p.profile || d.Host != p.host || d.Ledger != p.ledger {
		return fmt.Errorf("the profile, the host and the ledger are read once at start (%s, %s, %s); a restart applies profile %s, host %s, ledger %s",
			p.profile, p.host, ledgerText(p.ledger), d.Profile, d.Host, ledgerText(d.Ledger))
	}
	return nil
}

func run(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("fingate-api", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":8443", "the address of the resource server, served with mutual TLS")
	authzListen := fs.String("authz-listen", ":8081", "the address of the internal authorisation API that Keycloak's consent step dials, served with TLS")
	healthListen := fs.String("health-listen", ":8080", "the address of /healthz and /readyz, plain HTTP")
	certFile := fs.String("cert-file", "", "the PEM file of the server certificate; required")
	keyFile := fs.String("key-file", "", "the PEM file of the certificate's private key; required")
	clientCAFile := fs.String("client-ca-file", "", "the PEM file of the authorities that issue client certificates; required")
	dbFile := fs.String("database-url-file", "", "the file that holds the PostgreSQL connection address; this or --database-dir is required")
	dbDir := fs.String("database-dir", "", "the folder of a binding of contract postgres v1, one file per key; this or --database-url-file is required")
	namespace := fs.String("namespace", "", "the namespace of the definitions ConfigMap; required")
	configMap := fs.String("definitions-configmap", definitions.ConfigMapName, "the name of the definitions ConfigMap")
	profilesDir := fs.String("profiles-dir", "", "the folder that holds one folder per profile; required")
	issuer := fs.String("issuer", "", "the realm's issuer, an https address; required")
	jwksURL := fs.String("jwks-url", "", "the https address of the realm's key set; required")
	issuerCAFile := fs.String("issuer-ca-file", "", "the PEM file of the authorities trusted for --jwks-url; default the system's")
	ledgerCAFile := fs.String("ledger-ca-file", "", "the PEM file of the authorities trusted for the ledger adapter's certificate; default the system's")
	openbaoURL := fs.String("openbao-url", "", "the address of OpenBao: https, or plain http to a Service of the cluster (.svc, .svc.cluster.local); needed by the payment and event operations")
	openbaoCA := fs.String("openbao-ca-file", "", "the PEM file of the authorities trusted for --openbao-url; default the system's")
	openbaoRole := fs.String("openbao-role", "fingate-api", "the Kubernetes sign-in role of OpenBao")
	tokenFile := fs.String("openbao-token-file", "", "the projected service-account token OpenBao accepts; needed by the payment and event operations")
	signingKey := fs.String("signing-key", "", "the transit key of OpenBao that signs the answers of the payment and event operations; needed by them")
	signingVersion := fs.Int("signing-key-version", 0, "the version of --signing-key that signs; needed by the payment and event operations")
	signingKid := fs.String("signing-kid", "", "the kid of the signing key in the bank's published key set; needed by the payment and event operations")
	signingIssuer := fs.String("signing-issuer", "", "the iss of the signatures, the bank; needed by the payment and event operations")
	trustAnchor := fs.String("trust-anchor", "", "the tan of the signatures, which a partner's signature carries too; needed by the payment and event operations")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) { _, _ = fmt.Fprintf(stderr, "fingate-api: "+format+"\n", a...) }
	usage := func(err error) int { logf("%v", err); return 2 }
	if fs.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	var missing []string
	for _, f := range []struct{ name, value string }{{"cert-file", *certFile}, {"key-file", *keyFile},
		{"client-ca-file", *clientCAFile}, {"database-url-file or --database-dir", *dbFile + *dbDir}, {"namespace", *namespace},
		{"profiles-dir", *profilesDir}, {"issuer", *issuer}, {"jwks-url", *jwksURL}} {
		if f.value == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	if len(missing) > 0 {
		return usage(fmt.Errorf("required: %s", strings.Join(missing, ", ")))
	}
	if *configMap == "" {
		return usage(errors.New("--definitions-configmap is empty"))
	}
	for _, f := range []struct{ name, value string }{{"issuer", *issuer}, {"jwks-url", *jwksURL}} {
		if err := httpsAddress(f.name, f.value); err != nil {
			return usage(err)
		}
	}
	kp := &keyPair{certFile: *certFile, keyFile: *keyFile}
	if _, err := kp.load(); err != nil {
		return usage(err)
	}
	clientCAs, err := readPartnerPool(*clientCAFile)
	if err != nil {
		return usage(err)
	}
	jwksClient := &http.Client{Timeout: 10 * time.Second}
	if *issuerCAFile != "" {
		roots, err := readPool(*issuerCAFile)
		if err != nil {
			return usage(err)
		}
		jwksClient.Transport = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	}
	ledgerTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	if *ledgerCAFile != "" {
		if ledgerTLS.RootCAs, err = readPool(*ledgerCAFile); err != nil {
			return usage(err)
		}
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var signer jws.Signer // nil, a nil interface, while the payment and event operations are not configured
	if signs := eventSettings(given); len(signs) > 0 {
		version := ""
		if *signingVersion != 0 {
			version = fmt.Sprint(*signingVersion)
		}
		var missing []string
		for _, f := range []struct{ name, value string }{{"openbao-url", *openbaoURL}, {"openbao-token-file", *tokenFile},
			{"signing-key", *signingKey}, {"signing-key-version", version}, {"signing-kid", *signingKid},
			{"signing-issuer", *signingIssuer}, {"trust-anchor", *trustAnchor}} {
			if f.value == "" {
				missing = append(missing, "--"+f.name)
			}
		}
		if len(missing) > 0 {
			return usage(fmt.Errorf("the payment and event operations take all of their settings or none: %s given, %s missing",
				strings.Join(signs, ", "), strings.Join(missing, ", ")))
		}
		if *openbaoRole == "" {
			return usage(fmt.Errorf("--openbao-role is empty"))
		}
		if *signingVersion < 0 {
			return usage(fmt.Errorf("--signing-key-version %d is not a positive version", *signingVersion))
		}
		if err := openbaoAddress("openbao-url", *openbaoURL); err != nil {
			return usage(err)
		}
		if _, err := os.Stat(*tokenFile); err != nil {
			return usage(err)
		}
		openbaoHTTP, err := httpsClient(*openbaoCA)
		if err != nil {
			return usage(err)
		}
		signer = &jws.Transit{
			Caller: &registrar.OpenBao{URL: strings.TrimSuffix(*openbaoURL, "/"), Role: *openbaoRole, TokenFile: *tokenFile,
				HTTP: openbaoHTTP},
			Key: *signingKey, Version: *signingVersion, Kid: *signingKid,
		}
	}
	partners := d.partners
	if partners == nil {
		partners = &http.Client{Timeout: 10 * time.Second}
	}
	dbURL, err := store.Address(*dbFile, *dbDir, "fingate-api")
	if err != nil {
		return usage(err)
	}

	apiLis, err := net.Listen("tcp", *listen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = apiLis.Close() }()
	authzLis, err := net.Listen("tcp", *authzListen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = authzLis.Close() }()
	healthLis, err := net.Listen("tcp", *healthListen)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = healthLis.Close() }()
	if d.listening != nil {
		d.listening(apiLis.Addr(), authzLis.Addr(), healthLis.Addr())
	}

	openStore := d.openStore
	if openStore == nil {
		openStore = func(ctx context.Context, url string) (database, error) { return store.OpenPostgres(ctx, url, nil) }
	}
	db, err := openStore(ctx, dbURL)
	if err != nil {
		return usage(fmt.Errorf("the database: %w", err))
	}
	if absent(db) {
		return usage(fmt.Errorf("the database: the store opened is nil"))
	}
	defer db.Close()
	openTable := d.openTable
	if openTable == nil {
		openTable = func(ctx context.Context, url string) (table, error) { return registrar.OpenTable(ctx, url) }
	}
	tbl, err := openTable(ctx, dbURL)
	if err != nil {
		return usage(fmt.Errorf("the registrar's table: %w", err))
	}
	if absent(tbl) {
		return usage(fmt.Errorf("the registrar's table: the table opened is nil"))
	}
	defer tbl.Close()
	kube := d.kube
	if kube == nil {
		kube = func() (kubernetes.Interface, error) {
			cfg, err := rest.InClusterConfig()
			if err != nil {
				return nil, err
			}
			return kubernetes.NewForConfig(cfg)
		}
	}
	client, err := kube()
	if err != nil {
		return usage(fmt.Errorf("the Kubernetes client: %w", err))
	}
	if absent(client) {
		return usage(fmt.Errorf("the Kubernetes client: the client made is nil"))
	}

	holder := &definitions.Holder{}
	inf := definitions.NewInformer(client, *namespace, *configMap, holder, (&pin{}).accept, logf)
	infCtx, stopInformer := context.WithCancel(ctx)
	informed := make(chan error, 1)
	go func() { informed <- inf.Run(infCtx) }()
	defer func() { stopInformer(); <-informed }()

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
	errorLog := log.New(stderr, "fingate-api: ", 0)
	healthSrv := &http.Server{Handler: health, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errorLog}
	served := make(chan error, 3)
	go func() { served <- healthSrv.Serve(healthLis) }()
	defer func() { _ = healthSrv.Close() }()

	logf("waiting for the definitions in ConfigMap %s/%s", *namespace, *configMap)
	select {
	case <-inf.Loaded():
	case err := <-served:
		logf("%v", err)
		return 1
	case <-ctx.Done():
		logf("stopped before the definitions were loaded")
		return 0
	}
	defs := holder.Current()
	dir := filepath.Join(filepath.Clean(*profilesDir), defs.Profile)
	prof, err := profile.LoadDir(dir)
	if err != nil {
		return usage(fmt.Errorf("profile %s: %w", defs.Profile, err))
	}
	keys := token.HTTPKeySource(jwksClient, *jwksURL)
	checker, err := token.New(token.Config{Profile: prof, Issuer: *issuer, Audience: "https://" + defs.Host,
		Keys: keys, Partners: holder, Consents: api.Consents{Store: db}, Table: tbl, Namespace: *namespace})
	if err != nil {
		return usage(err)
	}
	ledgerConn, err := ledgerclient.Dial(defs.Ledger.Target, defs.Ledger.ServerName, ledgerTLS)
	if err != nil {
		return usage(err)
	}
	defer func() { _ = ledgerConn.Close() }()
	ledger := ledgerclient.New(ledgerConn, 0)
	srv, err := api.New(api.Config{Profile: prof, Documents: os.DirFS(dir), Definitions: holder, Checker: checker, Store: db,
		Ledger: ledger, Payments: db, Outbox: db, Signer: signer, SigningIssuer: *signingIssuer, TrustAnchor: *trustAnchor,
		PartnerKeys: func(ctx context.Context, uri string) ([]byte, error) { return token.HTTPKeySource(partners, uri)(ctx) }})
	if err != nil {
		return usage(err)
	}
	authzSrv, err := authz.New(authz.Config{Profile: prof, Issuer: *issuer, Keys: keys, Store: db, Ledger: ledger, Logf: logf})
	if err != nil {
		return usage(err)
	}
	apiSrv := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errorLog,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, CipherSuites: fapiSuites, GetCertificate: kp.getCertificate,
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs}}
	authzHTTP := &http.Server{Handler: authzSrv, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errorLog,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, CipherSuites: fapiSuites, GetCertificate: kp.getCertificate}}
	go func() { served <- apiSrv.ServeTLS(apiLis, "", "") }()
	go func() { served <- authzHTTP.ServeTLS(authzLis, "", "") }()
	ready.Store(true)
	events := "the payment and event operations are not configured and answer 503"
	if signer != nil {
		events = fmt.Sprintf("the payment and event operations sign with version %d of transit key %s as %s", *signingVersion, *signingKey, *signingKid)
	}
	logf("serving the resource server on %s with mutual TLS, profile %s, host %s, ledger %s; the authorisation API on %s with TLS; health on %s; %s",
		apiLis.Addr(), defs.Profile, defs.Host, ledgerText(defs.Ledger), authzLis.Addr(), healthLis.Addr(), events)
	select {
	case err := <-served:
		logf("%v", err)
		return 1
	case <-ctx.Done():
	}
	ready.Store(false)
	sctx, cancel := context.WithTimeout(context.Background(), stopGrace)
	defer cancel()
	_ = apiSrv.Shutdown(sctx)
	_ = authzHTTP.Shutdown(sctx)
	_ = healthSrv.Shutdown(sctx)
	logf("stopped")
	return 0
}
