// Command fingate-registrar requests the sign-in clients of the open-banking partners'
// applications and signs their certificate requests. It writes no key pair and returns no private
// key: a partner sends a certificate request, and the registrar has it signed through the PKI role
// fingate-partner of OpenBao.
//
// Usage:
//
//	fingate-registrar (--database-url-file <file> | --database-dir <folder>) --namespace <namespace> --profiles-dir <folder>
//	    --openbao-url <https address, or http to a .svc Service> --openbao-token-file <file>
//	    [--openbao-ca-file <ca.crt>] [--openbao-role fingate-registrar]
//	    [--definitions-configmap fingate-definitions] [--ttl 8760h] [--health-listen :8080]
//
// The definitions of the installation are read from a ConfigMap of its own namespace through an
// informer. The registrar holds no credential at the sign-in service and never calls it. For each
// application of the definitions it records the client it wants in the table registrar_clients
// and writes it as a PartnerClient object of its namespace (registrar.PartnerClientResource): the
// partner, the application, the redirect URIs, the certificate thumbprint and whether the client
// is active or suspended. The organization controller, the only writer of the realm, validates
// the object, builds the client from constants and writes its answer to the object's status; the
// registrar watches its objects and records the answer in the table. The objects are a projection
// of the table: the registrar writes them again at start and on every change it sees, and deletes
// an object the table holds no row for.
//
// The portal adds certificate requests to the table registrar_certificate_requests; the
// registrar claims each pending one for a lease, checks it, has it signed and records the
// certificate, or refuses it with the reason; an outcome is written only while the claim is
// still held. A request is signed only for an application whose client the organization
// controller has made ready. A request that holds a private key is refused and its text erased. A
// certificate names the partner's application inside the Organization (registrar.Names), never the
// registrar. The registrar signs in to OpenBao with the service-account token of
// --openbao-token-file, read on every sign-in. The migrations of both tables are applied at
// start.
//
// A full pass runs at start; the clients are passed again at once on a new version of the
// definitions and on a change of a PartnerClient object, and the requests at once when one is
// added or the listener connects again. Nothing is looked at on a period: the only timers are the
// end of the first lease on a pending request (a lapsed claim is taken again) and the retry of a
// failed pass.
//
// The health listener answers GET /healthz with 200 while the program runs, and GET /readyz with
// 200 only once the definitions are loaded and while the database answers, 503 otherwise.
//
// Exit codes: 0 stopped by a signal; 1 the health listener failed; 2 it could not start (a wrong
// flag, a file that cannot be read, an address that cannot be listened on, a database that cannot
// be reached or migrated).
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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// listenRetry is the wait before the registrar listens again for new requests after the
// connection failed; it runs a pass over the requests as soon as it listens again, which finds a
// request whose notice was missed meanwhile.
const listenRetry = 5 * time.Second

// database is the registrar's tables.
type database interface {
	registrar.Tables
	Listen(ctx context.Context, wake chan<- struct{}) error
	Ping(ctx context.Context) error
	Close()
}

// deps are what run takes from outside. A nil field takes the real one.
type deps struct {
	kube      func() (kubernetes.Interface, error)                    // nil: the in-cluster client
	dyn       func() (dynamic.Interface, error)                       // nil: the in-cluster dynamic client
	openStore func(ctx context.Context, url string) (database, error) // nil: registrar.Open
	listening func(health net.Addr)                                   // called when the address is bound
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

// httpsClient trusts only the authorities of caFile when it is given, the system's otherwise.
func httpsClient(caFile string) (*http.Client, error) {
	c := &http.Client{Timeout: 30 * time.Second}
	if caFile != "" {
		roots, err := readPool(caFile)
		if err != nil {
			return nil, err
		}
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	}
	return c, nil
}

// openbaoAddress is the rule of --openbao-url: https to any host, plain http only to a Service of
// the cluster (a host ending in .svc or .svc.cluster.local, the address every in-cluster client
// of the platform's OpenBao uses), never a path, never an empty host.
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

// profiles loads the security rules of a profile from its folder once.
type profiles struct {
	dir  string
	mu   sync.Mutex
	read map[string]profile.Security
}

func (p *profiles) security(id string) (profile.Security, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.read[id]; ok {
		return s, nil
	}
	dir := filepath.Join(p.dir, id)
	if id == "" || filepath.Dir(dir) != p.dir {
		return profile.Security{}, fmt.Errorf("the profile name %q is not a folder of %s", id, p.dir)
	}
	prof, err := profile.LoadDir(dir)
	if err != nil {
		return profile.Security{}, err
	}
	p.read[id] = prof.Security
	return prof.Security, nil
}

func run(ctx context.Context, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("fingate-registrar", flag.ContinueOnError)
	fs.SetOutput(stderr)
	healthListen := fs.String("health-listen", ":8080", "the address of /healthz and /readyz, plain HTTP")
	dbFile := fs.String("database-url-file", "", "the file that holds the PostgreSQL connection address; this or --database-dir is required")
	dbDir := fs.String("database-dir", "", "the folder of a binding of contract postgres v1, one file per key; this or --database-url-file is required")
	namespace := fs.String("namespace", "", "the namespace of the definitions ConfigMap, of the PartnerClient objects and of the registrar; required")
	configMap := fs.String("definitions-configmap", definitions.ConfigMapName, "the name of the definitions ConfigMap")
	profilesDir := fs.String("profiles-dir", "", "the folder that holds one folder per profile; required")
	openbaoURL := fs.String("openbao-url", "", "the address of OpenBao: https, or plain http to a Service of the cluster (.svc, .svc.cluster.local); required")
	openbaoCA := fs.String("openbao-ca-file", "", "the PEM file of the authorities trusted for --openbao-url; default the system's")
	openbaoRole := fs.String("openbao-role", "fingate-registrar", "the Kubernetes sign-in role of OpenBao")
	tokenFile := fs.String("openbao-token-file", "", "the projected service-account token OpenBao accepts; required")
	ttl := fs.Duration("ttl", registrar.MaxPartnerTTL, "the validity asked for each certificate, at most the role's longest")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) { _, _ = fmt.Fprintf(stderr, "fingate-registrar: "+format+"\n", a...) }
	usage := func(err error) int { logf("%v", err); return 2 }
	if fs.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	var missing []string
	for _, f := range []struct{ name, value string }{{"database-url-file or --database-dir", *dbFile + *dbDir}, {"namespace", *namespace},
		{"profiles-dir", *profilesDir}, {"openbao-url", *openbaoURL}, {"openbao-token-file", *tokenFile}} {
		if f.value == "" {
			missing = append(missing, "--"+f.name)
		}
	}
	if len(missing) > 0 {
		return usage(fmt.Errorf("required: %s", strings.Join(missing, ", ")))
	}
	for _, f := range []struct{ name, value string }{{"definitions-configmap", *configMap}, {"openbao-role", *openbaoRole}} {
		if f.value == "" {
			return usage(fmt.Errorf("--%s is empty", f.name))
		}
	}
	if *ttl <= 0 {
		return usage(fmt.Errorf("--ttl %s is not a positive time", *ttl))
	}
	if *ttl > registrar.MaxPartnerTTL {
		return usage(fmt.Errorf("--ttl %s is above %s, the longest lifetime of a partner certificate", *ttl, registrar.MaxPartnerTTL))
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
	dbURL, err := store.Address(*dbFile, *dbDir, "fingate-registrar")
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
	openStore := d.openStore
	if openStore == nil {
		openStore = func(ctx context.Context, url string) (database, error) { return registrar.Open(ctx, url, nil) }
	}
	db, err := openStore(ctx, dbURL)
	if err != nil {
		return usage(fmt.Errorf("the database: %w", err))
	}
	defer db.Close()
	kube, dyn := d.kube, d.dyn
	if kube == nil {
		kube = func() (kubernetes.Interface, error) {
			cfg, err := rest.InClusterConfig()
			if err != nil {
				return nil, err
			}
			return kubernetes.NewForConfig(cfg)
		}
	}
	if dyn == nil {
		dyn = func() (dynamic.Interface, error) {
			cfg, err := rest.InClusterConfig()
			if err != nil {
				return nil, err
			}
			return dynamic.NewForConfig(cfg)
		}
	}
	client, err := kube()
	if err != nil {
		return usage(fmt.Errorf("the Kubernetes client: %w", err))
	}
	dynClient, err := dyn()
	if err != nil {
		return usage(fmt.Errorf("the Kubernetes client: %w", err))
	}
	objects, err := registrar.NewKube(dynClient, *namespace)
	if err != nil {
		return usage(err)
	}

	holder := &definitions.Holder{}
	inf := definitions.NewInformer(client, *namespace, *configMap, holder, nil, logf)
	work, stopWork := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { stopWork(); wg.Wait() }()
	wg.Add(1)
	go func() { defer wg.Done(); _ = inf.Run(work) }()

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
	healthSrv := &http.Server{Handler: health, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(stderr, "fingate-registrar: ", 0)}
	served := make(chan error, 1)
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
	if err := objects.Start(work); err != nil {
		if ctx.Err() != nil {
			logf("stopped before the PartnerClient objects were listed")
			return 0
		}
		return usage(err)
	}
	ready.Store(true)

	wake := make(chan struct{}, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			err := db.Listen(work, wake)
			if work.Err() != nil {
				return
			}
			logf("new requests: %v; listening again in %s", err, listenRetry)
			select {
			case <-work.Done():
				return
			case <-time.After(listenRetry):
			}
		}
	}()
	bao := &registrar.OpenBao{URL: *openbaoURL, Role: *openbaoRole, TokenFile: *tokenFile, HTTP: openbaoHTTP}
	w := &registrar.Worker{
		Definitions: holder,
		Security:    (&profiles{dir: filepath.Clean(*profilesDir), read: map[string]profile.Security{}}).security,
		Namespace:   *namespace,
		Objects:     objects,
		PKI:         &registrar.PKI{OpenBao: bao, Namespace: *namespace, TTL: ttl.String()},
		Tables:      db, Logf: logf,
	}
	wg.Add(1)
	go func() { defer wg.Done(); w.Run(work, wake) }()
	logf("requesting the partner clients as PartnerClient objects of namespace %s; health on %s", *namespace, healthLis.Addr())
	select {
	case err := <-served:
		logf("%v", err)
		return 1
	case <-ctx.Done():
	}
	ready.Store(false)
	logf("stopped")
	return 0
}
