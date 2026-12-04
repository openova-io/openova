// access-controller — the controller of the access kinds AccessTarget,
// AccessGrant and AccessSession (ADR-0033), installed by bp-guacamole in the primary region
// only (decision A21). The flags are rendered by
// platform/guacamole/chart/templates/controller-deployment.yaml.
//
// Port 8080 serves /healthz and /metrics, whether or not this copy holds the
// lease; the broker of a later package serves its routes on the same port.
// Port 8081 takes the reports of the session agents (internal/broker).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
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
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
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
	var (
		httpAddr, fqdn, region, natsURL, sessionNS, denied string
		internalAddr, recordingLimit, proxyCAFile          string
		ttlDays                                            int
		leaderElect                                        bool
	)
	flag.StringVar(&httpAddr, "http-address", ":8080", "Address of /healthz and /metrics.")
	flag.StringVar(&fqdn, "sovereign-fqdn", "", "FQDN of the Sovereign (chart value access.sovereignFQDN).")
	flag.StringVar(&region, "region-id", "", "Id of this region (chart value access.regionID).")
	flag.StringVar(&natsURL, "nats-url", "", "NATS URL of the stream CATALYST_ORG (chart value access.nats.url).")
	flag.StringVar(&sessionNS, "session-namespace", "", "Namespace of the session pods of kind pod and of the lease: the release namespace.")
	flag.StringVar(&denied, "denied-target-namespaces", "", "Comma-separated namespaces a target of kind pod may not be in.")
	flag.StringVar(&internalAddr, "internal-address", ":8081", "Address of the internal port: the reports of the session agents.")
	flag.StringVar(&recordingLimit, "recording-volume-size-limit", "2Gi", "Size limit of a session pod's recording volume.")
	flag.StringVar(&proxyCAFile, "proxy-ca-file", "", "The exec proxy's own authority, a public certificate, read at each session start; without it no session of kind pod starts.")
	flag.IntVar(&ttlDays, "session-object-ttl-days", 30, "Days a Closed or Failed session object is kept, 7 to 365.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Hold a lease, so one copy reconciles.")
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
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	fatal(mgr.Add(httpServer{srv: &http.Server{Addr: httpAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}}), "add the HTTP server", 1)
	deniedList := []string{}
	for _, ns := range strings.Split(denied, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			deniedList = append(deniedList, ns)
		}
	}
	fatal((&controller.TargetReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), SessionNamespace: sessionNS,
		DeniedNamespaces: deniedList}).SetupWithManager(mgr), "set up the target reconciler", 1)
	fatal((&controller.GrantReconciler{Client: mgr.GetClient(), Events: pub, Source: source, Now: time.Now}).SetupWithManager(mgr),
		"set up the grant reconciler", 1)
	_, err = setupSessions(mgr, sessionNS, internalAddr, recordingLimit, proxyCAFile, ttlDays, os.Getenv)
	fatal(err, "set up the session reconciler", 1)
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
func newManager(cfg *rest.Config, leaderElect bool, sessionNS string) (ctrl.Manager, error) {
	return ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                leaderElect,
		LeaderElectionID:              "access-controller.access.openova.io",
		LeaderElectionNamespace:       sessionNS,
		LeaderElectionReleaseOnCancel: true,
		Cache:                         cache.Options{ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{kinds.LabelSession: "true"})}}},
	})
}

// setupSessions adds the internal port and the session reconciler (ACC-104),
// which it returns.
func setupSessions(mgr ctrl.Manager, sessionNS, internalAddr, recordingLimit, proxyCAFile string, ttlDays int, getenv func(string) string) (*controller.SessionReconciler, error) {
	limit, err := resource.ParseQuantity(recordingLimit)
	if err != nil || ttlDays < 7 || ttlDays > 365 {
		return nil, fmt.Errorf("--recording-volume-size-limit %q or --session-object-ttl-days %d is not valid: %v", recordingLimit, ttlDays, err)
	}
	signals := broker.NewSignals()
	if err := mgr.Add(broker.Server{Addr: internalAddr, Handler: &broker.Internal{Reader: mgr.GetClient(), Signals: signals, Wait: 10 * time.Second}}); err != nil {
		return nil, err
	}
	env := kinds.Env{AccessNamespace: sessionNS, ProxyHost: "k8s-ws-proxy.catalyst-system.svc.cluster.local", ProxyPort: 8443, RecordingLimit: limit,
		Images: map[string]string{"guacd": getenv("ACCESS_IMAGE_GUACD"), "agent": getenv("ACCESS_IMAGE_AGENT")},
		Ingest: "http://access-controller." + sessionNS + ".svc.cluster.local:8081"}
	r := &controller.SessionReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Env: env, ProxyCAFile: proxyCAFile, Signals: signals,
		TTL: time.Duration(ttlDays) * 24 * time.Hour, Now: time.Now}
	return r, r.SetupWithManager(mgr)
}
