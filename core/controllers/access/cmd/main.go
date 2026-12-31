// access-controller — the controller of the access kinds AccessTarget,
// AccessGrant and AccessSession (ADR-0033), installed by bp-guacamole in every
// region; each opens the sessions of its own region's targets (ACC-250). The flags are rendered by
// platform/guacamole/chart/templates/controller-deployment.yaml.
//
// Port 8080 serves /healthz and /metrics on every copy, and /readyz and the
// broker's routes (internal/broker, ACC-107), which the gate reaches on the leader.
// Port 8081 takes the reports of the session agents and the chunks of their
// recordings (internal/broker). The subcommand verify checks one recording
// (internal/recording, ACC-111), through OpenBao or with a file of the transit
// key's public keys; probe-locks tries to delete its versions; probe-lock-end shows
// with objects of its own that a version can be deleted once its lock has ended.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/controller"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
	"github.com/openova-io/openova/core/controllers/access/internal/openbao"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
	"github.com/openova-io/openova/core/controllers/access/web"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(accessv1.AddToScheme(scheme))
}

// httpServer serves /healthz and /metrics on every copy, leader or not.
type httpServer struct{ srv *http.Server }

func (h httpServer) NeedLeaderElection() bool { return false }

func (h httpServer) Start(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.srv.Shutdown(shut)
	}()
	if err := h.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "verify" {
		os.Exit(verify(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "probe-locks" {
		os.Exit(probeLocks(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "probe-lock-end" {
		os.Exit(probeLockEnd(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	var (
		httpAddr, fqdn, region, natsURL, sessionNS, denied string
		internalAddr, recordingLimit, proxyCAFile          string
		reviewRules                                        string
		ttlDays, maxPerGrant, idleMinutes                  int
		breakGlassGroup                                    string
		leaderElect                                        bool
	)
	flag.StringVar(&httpAddr, "http-address", ":8080", "Address of /healthz and /metrics.")
	flag.StringVar(&fqdn, "sovereign-fqdn", "", "FQDN of the Sovereign (chart value access.sovereignFQDN).")
	flag.StringVar(&region, "region-id", "", "Id of this region (chart value access.regionID).")
	flag.StringVar(&natsURL, "nats-url", "", "NATS URL of the stream CATALYST_ORG (chart value access.nats.url).")
	flag.StringVar(&sessionNS, "session-namespace", "", "Namespace of the session pods of kind pod and of the lease: the release namespace.")
	flag.StringVar(&denied, "denied-target-namespaces", "", "Comma-separated namespaces a target may not be in.")
	flag.StringVar(&internalAddr, "internal-address", ":8081", "Address of the internal port: the reports of the session agents.")
	flag.StringVar(&recordingLimit, "recording-volume-size-limit", "2Gi", "Size limit of a session pod's recording volume.")
	flag.StringVar(&proxyCAFile, "proxy-ca-file", "", "The exec proxy's own authority, a public certificate, read at each session start; without it no session of kind pod starts.")
	flag.StringVar(&reviewRules, "review-rules-file", "", "The rule file the sessions are reviewed against, read once at start (the chart's files/review-rules.yaml).")
	flag.IntVar(&ttlDays, "session-object-ttl-days", 30, "Days a Closed or Failed session object is kept, 7 to 365.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Hold a lease, so one copy reconciles.")
	flag.IntVar(&maxPerGrant, "max-concurrent-per-grant", 2, "Open sessions a grant may have, 1 to 5 (access.session.maxConcurrentPerGrant).")
	flag.IntVar(&idleMinutes, "idle-timeout-minutes", 15, "Minutes without key or mouse input that end a session, 5 to 60 (access.session.idleTimeoutMinutes).")
	flag.StringVar(&breakGlassGroup, "break-glass-group", "sovereign-admins", "The group whose members may open a session without a grant (access.breakGlass.group).")
	tok := &broker.Tokens{} // the gate's ID token: chart values access.signOn and access.sovereignFQDN
	flag.StringVar(&tok.Issuer, "token-issuer", "", "The issuer of the gate's ID token, https://auth.<sovereign FQDN>/realms/<realm>.")
	flag.StringVar(&tok.Audience, "token-audience", "", "The audience of the gate's ID token: the gate's client id.")
	flag.StringVar(&tok.KeysURL, "token-keys-url", "", "The realm's key document, which signs the gate's ID token.")
	flag.StringVar(&tok.RegionAudience, "token-region-audience", "", "The client id of this region's own gate, whose ID token is taken too; empty: none (ACC-250).")
	var regionalHosts string
	flag.StringVar(&regionalHosts, "regional-hostnames", "", "Comma-separated <region id>=<host> of each region's broker; one of another region's target is opened there (ACC-250).")
	rec := &recordingFlags{}
	rec.bind(flag.CommandLine)
	rf := &reviewFlags{}
	rf.bind(flag.CommandLine)
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	source, err := events.Source(fqdn, region)
	if err == nil && (natsURL == "" || sessionNS == "") {
		err = errors.New("--nats-url and --session-namespace are required")
	}
	fatal(err, "invalid flags", 2)
	// Events are written ahead (decision A16): without the stream no grant
	// may change phase, so the controller does not start without it.
	pub, err := natsbus.NewPublisher(natsURL)
	fatal(err, "connect to NATS", 1)
	mgr, err := newManager(ctrl.GetConfigOrDie(), leaderElect, sessionNS)
	fatal(err, "create the manager", 1)
	deniedList := []string{}
	for _, ns := range strings.Split(denied, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			deniedList = append(deniedList, ns)
		}
	}
	fatal((&controller.GrantReconciler{Client: mgr.GetClient(), Events: pub, Source: source, Now: time.Now}).SetupWithManager(mgr),
		"set up the grant reconciler", 1)
	sessions, err := setupSessions(mgr, sessionNS, internalAddr, recordingLimit, proxyCAFile, reviewRules, ttlDays, rec, os.Getenv)
	fatal(err, "set up the session reconciler", 1)
	// The SSH roles of the targets of kind ssh are written with the same login, checked by setupSessions.
	fatal((&controller.TargetReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), SessionNamespace: sessionNS,
		DeniedNamespaces: deniedList, Roles: rec.client()}).SetupWithManager(mgr), "set up the target reconciler", 1)
	sessions.Events, sessions.Source, sessions.Sovereign, sessions.Region = pub, source, fqdn, region
	sessions.Remover.Events, sessions.Remover.Source = pub, source
	handler, err := setupBroker(mgr, sessions, "https://guacamole."+fqdn, regionalHosts, breakGlassGroup, maxPerGrant, idleMinutes, tok, rf)
	fatal(err, "set up the broker", 1)
	fatal(mgr.Add(httpServer{srv: &http.Server{Addr: httpAddr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}}), "add the HTTP server", 1)
	setupLog.Info("starting access-controller", "source", source, "sessionNamespace", sessionNS, "deniedTargetNamespaces", deniedList)
	err = mgr.Start(ctrl.SetupSignalHandler())
	pub.Close()
	fatal(err, "manager exited", 1)
}

// fatal logs err and ends the process with code when err is not nil.
func fatal(err error, msg string, code int) {
	if err != nil {
		setupLog.Error(err, msg)
		os.Exit(code)
	}
}

// newManager makes the manager. Of all pods its cache holds only the session
// pods (the label access.openova.io/session); a target's pods are read past it.
// Of all ConfigMaps it lists and watches only the list of accounts, by name in
// sessionNS, so the Role binds get, list and watch to that one name.
func newManager(cfg *rest.Config, leaderElect bool, sessionNS string) (ctrl.Manager, error) {
	return ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                leaderElect,
		LeaderElectionID:              "access-controller.access.openova.io",
		LeaderElectionNamespace:       sessionNS,
		LeaderElectionReleaseOnCancel: true,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{kinds.LabelSession: "true"})},
			&corev1.ConfigMap{}: {Namespaces: map[string]cache.Config{sessionNS: {}}, Field: fields.OneTermEqualSelector("metadata.name", controller.AccountsConfigMap)}}},
	})
}

// setupSessions adds the internal port, with the ingest of the recordings,
// and the session reconciler (ACC-104, ACC-111), which it returns. Without
// the recording store and the signer it fails: no session runs unrecorded;
// nor without the review's rule file, which a target reviews by default.
func setupSessions(mgr ctrl.Manager, sessionNS, internalAddr, recordingLimit, proxyCAFile, reviewRules string, ttlDays int, rec *recordingFlags, getenv func(string) string) (*controller.SessionReconciler, error) {
	limit, err := resource.ParseQuantity(recordingLimit)
	if err != nil || ttlDays < 7 || ttlDays > 365 {
		return nil, fmt.Errorf("--recording-volume-size-limit %q or --session-object-ttl-days %d is not valid: %v", recordingLimit, ttlDays, err)
	}
	store, signer, err := rec.open()
	if err != nil {
		return nil, err
	}
	rules, err := review.Load(reviewRules)
	if err != nil {
		return nil, fmt.Errorf("--review-rules-file %q: %w", reviewRules, err)
	}
	signals := broker.NewSignals()
	ingest := &broker.Ingest{Store: store, Wake: signals.Wake, Every: 5 * time.Second, Now: time.Now, Review: review.New(rules, time.Now)}
	internal := &broker.Internal{Reader: mgr.GetClient(), Signals: signals, Wait: 10 * time.Second, Ingest: ingest}
	if err := mgr.Add(broker.Server{Addr: internalAddr, Handler: internal}); err != nil {
		return nil, err
	}
	env := kinds.Env{AccessNamespace: sessionNS, ProxyHost: "k8s-ws-proxy.catalyst-system.svc.cluster.local", ProxyPort: 8443, RecordingLimit: limit,
		Images: map[string]string{"guacd": getenv("ACCESS_IMAGE_GUACD"), "agent": getenv("ACCESS_IMAGE_AGENT"),
			"dbProxy": getenv("ACCESS_IMAGE_DB_PROXY"), "toolPsql": getenv("ACCESS_IMAGE_TOOL_PSQL"), "browser": getenv("ACCESS_IMAGE_BROWSER"),
			"toolDbDesktop": getenv("ACCESS_IMAGE_TOOL_DB_DESKTOP")},
		PullSecrets: names(getenv("ACCESS_SESSION_PULL_SECRETS")),
		Ingest:      "http://access-controller." + sessionNS + ".svc.cluster.local:8081"}
	remover := &controller.Remover{Store: store, Sessions: mgr.GetAPIReader(), Now: time.Now}
	if err := mgr.Add(remover); err != nil {
		return nil, err
	}
	r := &controller.SessionReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Env: env, ProxyCAFile: proxyCAFile, Signals: signals, Internal: internal,
		TTL: time.Duration(ttlDays) * 24 * time.Hour, Now: time.Now, Ingest: ingest, Store: store, Remover: remover, Signer: signer, KeyVersion: rec.keyVersion, Tokens: rec.client()}
	return r, r.SetupWithManager(mgr)
}

// names splits a comma-separated list of names and leaves out the empty ones.
func names(list string) []string {
	var out []string
	for _, n := range strings.Split(list, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// recordingFlags name the recording store (ACC-111): the directory of the
// bucket's binding files, mounted from OpenBao, never a Secret; and the
// controller's own OpenBao login, by which the transit key signs and
// verifies the manifests.
type recordingFlags struct {
	bindingDir, openbaoAddr, openbaoRole, tokenFile, transitKey, openbaoCAFile string
	keyVersion                                                                 int
}

func (c *recordingFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&c.bindingDir, "recording-binding-dir", "/bindings/recordings", "Directory of the recording bucket's binding files, mounted from OpenBao.")
	fs.StringVar(&c.openbaoAddr, "openbao-address", "", "Address of OpenBao, http(s)://host:port.")
	fs.StringVar(&c.openbaoCAFile, "openbao-ca-file", storetls.DefaultCAFile, "The listener CA of OpenBao (key ca.crt of the ConfigMap openbao-listener-ca), the only CA an https address is trusted by.")
	fs.StringVar(&c.openbaoRole, "openbao-role", "access-binder", "The controller's Kubernetes auth role in OpenBao.")
	fs.StringVar(&c.tokenFile, "openbao-token-file", "/var/run/secrets/openbao/token", "The projected service-account token of audience openbao.")
	fs.StringVar(&c.transitKey, "transit-key", "access-recordings", "The transit key that signs and verifies the manifests.")
	fs.IntVar(&c.keyVersion, "transit-key-version", 1, "The version of the transit key that signs the manifests; each manifest names it.")
}

// open gives the recording store and the signer of the manifests; each flag
// is required.
func (c *recordingFlags) open() (recording.S3, openbao.Transit, error) {
	u, err := url.Parse(c.openbaoAddr)
	if c.bindingDir == "" || c.openbaoRole == "" || c.tokenFile == "" || c.transitKey == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return recording.S3{}, openbao.Transit{}, fmt.Errorf("--recording-binding-dir %q, --openbao-address %q (an http or https address), --openbao-role %q, --openbao-token-file %q and --transit-key %q "+
			"are each needed: the store the recordings are put in and the key their manifests are signed with", c.bindingDir, c.openbaoAddr, c.openbaoRole, c.tokenFile, c.transitKey)
	}
	if c.keyVersion < 1 {
		return recording.S3{}, openbao.Transit{}, fmt.Errorf("--transit-key-version %d is not a version of the transit key: the versions count from 1", c.keyVersion)
	}
	return recording.S3{Dir: c.bindingDir}, openbao.Transit{Client: c.client(), Key: c.transitKey, Version: c.keyVersion}, nil
}

// client is the controller's own OpenBao login: it signs the manifests,
// writes the SSH roles of the targets of kind ssh and revokes, at its close,
// the token of a database session's pod (ACC-132).
func (c *recordingFlags) client() *openbao.Client {
	return &openbao.Client{Addr: c.openbaoAddr, Role: c.openbaoRole, TokenFile: c.tokenFile, CAFile: c.openbaoCAFile}
}

// verifier gives the store and what checks the signature of a manifest: the
// public keys of the transit key read from keyFile, without OpenBao, so a
// party that cannot sign judges a recording; without keyFile, OpenBao's
// transit verify.
func (c *recordingFlags) verifier(keyFile string) (recording.Store, recording.Verifier, error) {
	if keyFile == "" {
		st, t, err := c.open()
		return st, t, err
	}
	b, err := os.ReadFile(filepath.Clean(keyFile))
	if err != nil {
		return nil, nil, fmt.Errorf("--public-key-file: %v", err)
	}
	keys, err := recording.ParsePublicKeys(b)
	if err != nil {
		return nil, nil, fmt.Errorf("--public-key-file %s: %v", keyFile, err)
	}
	if c.bindingDir == "" {
		return nil, nil, errors.New("--recording-binding-dir is needed: the store the recordings are read from")
	}
	return recording.S3{Dir: c.bindingDir}, keys, nil
}

// verdict is the one JSON line of the subcommand verify.
type verdict struct {
	Prefix   string              `json:"prefix"`
	Verdict  string              `json:"verdict"` // valid, integrity-failed, no-longer-kept or not-checked
	Detail   string              `json:"detail,omitempty"`
	Manifest *recording.Manifest `json:"manifest,omitempty"`
}

// verify is `access-controller verify --prefix <prefix>`, run in the
// controller's pod with its flags: it checks one recording with the
// controller's binding and transit key, prints one verdict, and ends 0 when
// the recording is whole, 1 when it is not, and 2 when it was not checked or
// is no longer kept.
// With --public-key-file it checks the signature with the public keys of the
// transit key in that file, without OpenBao, so it needs only the binding
// that reads the store: an auditor who cannot sign judges the recording.
func verify(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(errOut)
	prefix := fs.String("prefix", "", "The recording, as the session's status.recording.prefix names it: org/<slug>/yyyy/mm/dd/<session uid>/ or platform/yyyy/mm/dd/<session uid>/.")
	keyFile := fs.String("public-key-file", "", "The answer of bao read -format=json transit/keys/<key>: the signature is checked with the public keys it holds, without OpenBao; without the flag, by OpenBao's transit verify.")
	rec := &recordingFlags{}
	rec.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, signer, err := rec.verifier(*keyFile)
	if err == nil && !recording.ValidPrefix(*prefix) {
		err = fmt.Errorf("--prefix %q is not the prefix of one session's recording", *prefix)
	}
	if err != nil {
		return report(out, verdict{Prefix: *prefix, Verdict: "not-checked", Detail: err.Error()}, 2)
	}
	return check(ctx, store, signer, *prefix, time.Now(), out)
}

// check verifies the recording under prefix and reports it: valid, with its
// manifest; no-longer-kept, from the end of its keeping time on, which it asks
// first, as every reader does;
// integrity-failed, with what is broken; or not-checked, when the store or
// OpenBao did not answer.
func check(ctx context.Context, st recording.Store, v recording.Verifier, prefix string, now time.Time, out io.Writer) int {
	var m *recording.Manifest
	_, ended, err := recording.Ended(ctx, st, prefix, now)
	if err == nil && ended == nil {
		m, err = recording.Verify(ctx, st, v, prefix)
	}
	var broken *recording.IntegrityError
	switch {
	case ended != nil:
		return report(out, verdict{Prefix: prefix, Verdict: "no-longer-kept", Detail: ended.NoLongerKept()}, 2)
	case errors.As(err, &broken):
		return report(out, verdict{Prefix: prefix, Verdict: "integrity-failed", Detail: broken.Detail}, 1)
	case err != nil:
		return report(out, verdict{Prefix: prefix, Verdict: "not-checked", Detail: err.Error()}, 2)
	}
	return report(out, verdict{Prefix: prefix, Verdict: "valid", Manifest: m}, 0)
}

func report(out io.Writer, v verdict, code int) int {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(out, "%s\n", b)
	return code
}

// probeLocks is `access-controller probe-locks --prefix <prefix>`, run like
// verify by the gate ACC-G06: with the controller's own binding it tries to
// delete every version of one recording, delete markers too.
func probeLocks(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("probe-locks", flag.ContinueOnError)
	fs.SetOutput(errOut)
	prefix := fs.String("prefix", "", "The recording, as the session's status.recording.prefix names it.")
	rec := &recordingFlags{}
	rec.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, _, err := rec.open()
	if err == nil && !recording.ValidPrefix(*prefix) {
		err = fmt.Errorf("--prefix %q is not the prefix of one session's recording", *prefix)
	}
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2
	}
	return tryDeletes(ctx, store, *prefix, out, errOut)
}

// versionStore is what probe-locks needs of the store; recording.S3 has it.
type versionStore interface {
	ListVersions(ctx context.Context, prefix string) ([]recording.Object, error)
	Delete(ctx context.Context, key, versionID string) error
}

// tryDeletes prints one line per version, `refused <key> <version>: <error>`
// or `deleted <key> <version>`, the key after the prefix. It ends 0 when every
// delete was refused, 1 when one was not, and 2 when there was nothing to try.
func tryDeletes(ctx context.Context, st versionStore, prefix string, out, errOut io.Writer) int {
	all, err := st.ListVersions(ctx, prefix)
	if err != nil || len(all) == 0 {
		_, _ = fmt.Fprintf(errOut, "the versions under %s: %d, %v\n", prefix, len(all), err)
		return 2
	}
	code := 0
	for _, o := range all {
		if err := st.Delete(ctx, o.Key, o.VersionID); err != nil {
			_, _ = fmt.Fprintf(out, "refused %s %s: %v\n", strings.TrimPrefix(o.Key, prefix), o.VersionID, err)
			continue
		}
		_, _ = fmt.Fprintf(out, "deleted %s %s\n", strings.TrimPrefix(o.Key, prefix), o.VersionID)
		code = 1
	}
	return code
}

// The times of probe-lock-end: how long its objects are locked, how far the
// store's clock may be from the pod's, how long after the end a refusal is
// waited out, and the pause between two rounds of deletes.
const (
	probeLock  = time.Minute
	probeSkew  = 5 * time.Second
	probeGrace = time.Minute
	probePause = 10 * time.Second
)

// probeLockEnd is `access-controller probe-lock-end`, run like probe-locks by
// the gate ACC-G06 (ACC-648): it shows what the removal of a recording rests
// on, that the store refuses to delete a version before its lock ends and
// deletes it after. It takes no prefix: it stores its own objects and touches
// no other.
func probeLockEnd(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("probe-lock-end", flag.ContinueOnError)
	fs.SetOutput(errOut)
	rec := &recordingFlags{}
	rec.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, _, err := rec.open()
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, probeLock+probeGrace+time.Minute)
	defer cancel()
	return tryLockEnd(ctx, store, "probes/"+string(uuid.NewUUID())+"/", time.Now, time.Sleep, out, errOut)
}

// lockStore is what probe-lock-end needs of the store; recording.S3 has it.
type lockStore interface {
	versionStore
	Put(ctx context.Context, key string, body []byte, meta map[string]string, retainUntil time.Time) error
}

// tryLockEnd stores two objects under prefix, which nothing else uses, each
// under a short lock: plain, and marked, which gets a delete marker beside its
// version, as anyone who may write can add one. It then tries to delete both
// versions, round after round, until the store has let both go, and deletes
// the marker. It prints `stored`, `refused` and `deleted` lines with the key
// after the prefix, then `gone`. It ends 0 when each version was refused before
// the end and is gone after it, 1 when the store did otherwise, and 2 when it
// could not be checked.
func tryLockEnd(ctx context.Context, st lockStore, prefix string, now func() time.Time, sleep func(time.Duration), out, errOut io.Writer) int {
	end := now().Add(probeLock).UTC().Truncate(time.Second)
	say := func(verb string, o recording.Object, rest string) {
		_, _ = fmt.Fprintf(out, "%s %s %s%s\n", verb, strings.TrimPrefix(o.Key, prefix), o.VersionID, rest)
	}
	stop := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(errOut, format+"\n", a...)
		return code
	}
	for _, name := range []string{"plain", "marked"} {
		if err := st.Put(ctx, prefix+name, []byte("probe-lock-end"), nil, end); err != nil {
			return stop(2, "%s was not stored: %v", name, err)
		}
	}
	locked, err := st.ListVersions(ctx, prefix)
	if err != nil || len(locked) != 2 {
		return stop(2, "the versions stored: %d, want 2, %v", len(locked), err)
	}
	for _, o := range locked {
		say("stored", o, " locked until "+end.Format(time.RFC3339))
	}
	if err := st.Delete(ctx, prefix+"marked", ""); err != nil {
		return stop(2, "no delete marker was added: %v", err)
	}
	if !now().Before(end.Add(-probeSkew)) {
		return stop(2, "the store took so long that no delete could be tried before %s", end.Format(time.RFC3339))
	}
	for {
		var held []recording.Object
		for _, o := range locked {
			at := now()
			err := st.Delete(ctx, o.Key, o.VersionID)
			switch {
			case err == nil && at.Before(end.Add(-probeSkew)):
				return stop(1, "%s was deleted at %s, before its lock ended", o.Key, at.UTC().Format(time.RFC3339))
			case err == nil:
				say("deleted", o, "")
			case !recording.Refused(err):
				return stop(2, "the delete of %s was not answered: %v", o.Key, err)
			case at.After(end.Add(probeGrace)):
				return stop(1, "%s is still refused at %s, after its lock ended: %v", o.Key, at.UTC().Format(time.RFC3339), err)
			default:
				say("refused", o, ": "+err.Error())
				held = append(held, o)
			}
		}
		// The two versions refused or let go, and the marker beside them.
		left, err := st.ListVersions(ctx, prefix)
		if err != nil {
			return stop(2, "the versions were not listed: %v", err)
		}
		if len(left) != len(held)+1 {
			return stop(1, "the store lists %d versions, want the %d it refused to delete and the delete marker", len(left), len(held))
		}
		if locked = held; len(locked) > 0 {
			sleep(probePause)
			continue
		}
		if err := st.Delete(ctx, left[0].Key, left[0].VersionID); err != nil {
			return stop(1, "the delete marker was not deleted: %v", err)
		}
		if left, err = st.ListVersions(ctx, prefix); err != nil {
			return stop(2, "the versions were not listed: %v", err)
		}
		if len(left) != 0 {
			return stop(1, "the store still lists %d versions", len(left))
		}
		_, _ = fmt.Fprintln(out, "gone")
		return 0
	}
}

// ready runs on the leader: it hands the broker every session of the informer
// (all of them first, so a restarted broker finds each open session) and each
// change; then /readyz is true, so the gate reaches only the leader, where the
// session reconciler takes the broker's reports.
type ready struct {
	ok      atomic.Bool
	cache   cache.Cache
	changed func(s *accessv1.AccessSession, deleted bool)
}

func (r *ready) NeedLeaderElection() bool { return true }

func (r *ready) Start(ctx context.Context) error {
	inf, err := r.cache.GetInformer(ctx, &accessv1.AccessSession{})
	if err != nil {
		return err
	}
	on := func(o any, deleted bool) {
		if d, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
			o = d.Obj
		}
		if s, ok := o.(*accessv1.AccessSession); ok {
			r.changed(s, deleted)
		}
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{AddFunc: func(o any) { on(o, false) },
		UpdateFunc: func(_, o any) { on(o, false) }, DeleteFunc: func(o any) { on(o, true) }}); err != nil {
		return err
	}
	r.ok.Store(r.cache.WaitForCacheSync(ctx))
	<-ctx.Done()
	r.ok.Store(false)
	return nil
}

// reviewFlags name the port of the review tools (ACC-203), the model alias of
// the review agent, which must keep data inside the Sovereign, and the review
// agent's account, the only one that calls the tools.
type reviewFlags struct {
	addr, alias, modelNamespace, agentNamespace, agentServiceAccount string
	disposer                                                         string
	// frameURL is the frame renderer's address (ACC-205), called with the
	// projected service-account token in frameTokenFile.
	frameURL, frameTokenFile string
}

func (c *reviewFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&c.disposer, "disposition-account", "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver",
		"User name of catalyst-api's account, the only one that sends a reviewer's disposition of a finding on the internal port (ACC-204); empty: none does.")
	fs.StringVar(&c.addr, "review-address", ":8082", "Address of the review tools, which the review agent calls (chart value access.review).")
	fs.StringVar(&c.alias, "review-model-alias", "", "The review agent's model alias (access.review.modelAlias); unless the model gateway's model of that name keeps data inside the Sovereign, every tool is refused, and so while it is empty.")
	fs.StringVar(&c.modelNamespace, "review-model-namespace", "model-gateway", "Namespace of the model gateway's models (access.review.modelNamespace).")
	fs.StringVar(&c.agentNamespace, "review-agent-namespace", "", "Namespace of the review agent's service account (access.review.agent.namespace); empty: no account calls the tools.")
	fs.StringVar(&c.agentServiceAccount, "review-agent-service-account", "", "The review agent's service account (access.review.agent.serviceAccount); empty: no account calls the tools.")
	fs.StringVar(&c.frameURL, "frame-renderer-url", "", "The frame renderer's address, http://host:port (access.frameRenderer); empty: no recording is indexed and the frame tool answers renderer-unavailable.")
	fs.StringVar(&c.frameTokenFile, "frame-token-file", "/var/run/secrets/access-frame/token", "The projected service-account token of audience "+broker.FrameAudience+" the controller calls the frame renderer with.")
}

// setupReview adds the review tools' port, on the broker b, with the rule file
// of the session reconciler's review: the leader alone serves it.
func setupReview(mgr ctrl.Manager, b *broker.Broker, r *controller.SessionReconciler, rf *reviewFlags) error {
	rv, err := newReview(b, r, rf)
	if err != nil {
		return err
	}
	return mgr.Add(broker.Server{Addr: rf.addr, Handler: rv})
}

// newReview builds the review tools of the flags rf on the broker b, with the
// rule file of the session reconciler's review. With a frame renderer, the
// frame tool asks it for frames and the session reconciler asks it to index
// each sealed recording (ACC-205); the renderer is a Deployment of its own,
// and this binary does not link it.
func newReview(b *broker.Broker, r *controller.SessionReconciler, rf *reviewFlags) (*broker.Review, error) {
	if rf == nil || rf.addr == "" {
		return nil, errors.New("--review-address is needed: the review tools have a port of their own")
	}
	var rules *review.Rules
	if r.Ingest != nil && r.Ingest.Review != nil {
		rules = r.Ingest.Review.Rules()
	}
	rv, err := broker.NewReview(b, rules, rf.alias, rf.modelNamespace, rf.agentNamespace, rf.agentServiceAccount)
	if err != nil || rf.frameURL == "" {
		return rv, err
	}
	if u, err := url.Parse(rf.frameURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || rf.frameTokenFile == "" {
		return nil, fmt.Errorf("--frame-renderer-url %q (an http or https address) and --frame-token-file %q are both needed to call the frame renderer", rf.frameURL, rf.frameTokenFile)
	}
	fc := &broker.FrameClient{URL: rf.frameURL, TokenFile: rf.frameTokenFile}
	rv.Frames, r.Frames = fc, fc
	return rv, nil
}

// regionsOf reads --regional-hostnames; a list that leaves out this region
// would send its own targets away, so it is refused (ACC-250).
func regionsOf(self, hosts string) (kinds.Regions, error) {
	m, err := kinds.ParseHosts(hosts)
	if err != nil {
		return kinds.Regions{}, fmt.Errorf("--regional-hostnames: %w", err)
	}
	r := kinds.Regions{Self: self, Hosts: m}
	if len(m) > 0 && r.Own() == "" {
		return kinds.Regions{}, fmt.Errorf("--regional-hostnames names no host of this region %q", self)
	}
	return r, nil
}

// setupBroker builds the broker on the session reconciler's reports and
// events, adds the review tools on it, and returns the handler of port 8080.
// hosts names each region's broker; when set, it names this region's too.
func setupBroker(mgr ctrl.Manager, r *controller.SessionReconciler, origin, hosts, group string, maxPerGrant, idleMinutes int, tok *broker.Tokens, rf *reviewFlags) (http.Handler, error) {
	if tok.Issuer == "" || tok.Audience == "" || tok.KeysURL == "" {
		return nil, fmt.Errorf("--token-issuer %q, --token-audience %q and --token-keys-url %q are each needed: the broker trusts no caller whose token it cannot verify", tok.Issuer, tok.Audience, tok.KeysURL)
	}
	tok.Client, tok.Now = &http.Client{Timeout: 10 * time.Second}, time.Now
	if maxPerGrant < 1 || maxPerGrant > 5 || idleMinutes < 5 || idleMinutes > 60 || group == "" || origin == "https://guacamole." {
		return nil, fmt.Errorf("--max-concurrent-per-grant %d (1 to 5), --idle-timeout-minutes %d (5 to 60), --break-glass-group %q or the origin %q is not valid",
			maxPerGrant, idleMinutes, group, origin)
	}
	regions, err := regionsOf(r.Region, hosts)
	if err != nil {
		return nil, err
	}
	b := &broker.Broker{Reader: mgr.GetAPIReader(), Client: mgr.GetClient(), Events: r.Events, Source: r.Source, Signals: r.Signals, Tokens: tok, Origin: origin, Regions: regions,
		BreakGlassGroup: group, MaxPerGrant: maxPerGrant, Idle: time.Duration(idleMinutes) * time.Minute, Now: time.Now,
		After: func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }, DialAgent: broker.DialAgent, Page: broker.Page(web.Files),
		Store: r.Store, Verifier: r.Signer, Live: r.Ingest}
	if err := setupReview(mgr, b, r, rf); err != nil {
		return nil, err
	}
	if r.Internal != nil { // set before the manager starts the internal port
		r.Internal.Broker, r.Internal.Disposer = b, rf.disposer
	}
	rd := &ready{cache: mgr.GetCache(), changed: b.Changed}
	if err := mgr.Add(rd); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !rd.ok.Load() {
			w.WriteHeader(http.StatusServiceUnavailable) // not the leader, or its cache is not synced
		}
	})
	mux.Handle("/", b)
	return mux, nil
}
