// cloud-controller keeps the cloud objects in front of a Sovereign's nodes in
// step with the nodes, from inside the Sovereign.
//
// It watches the Nodes that match --member-selector (empty: every node). On
// the add or delete of such a node, or a change of its internal addresses, it
// converges the members of both load balancers of its own region — "gateway"
// at the host ports 443/80 and "console" at 8443/8080 — to exactly the
// internal addresses of those nodes, through the cloud adapter --provider.
// The load balancers are found by their exact names, built from
// --sovereign-fqdn, --deployment-id, --region-key and --primary-region-key
// (the kit's SOVEREIGN_REGION_KEY and SOVEREIGN_PRIMARY_REGION). When
// --route-cronjob (namespace/name) is set it also starts one Job of that
// CronJob, so the pod routes follow the same event. It runs no timer: a
// failed reconcile is retried by the work queue's backoff.
//
// After every reconcile it writes the ConfigMap cloud-controller-status in
// the namespace of the pod (POD_NAMESPACE): the keys gateway and console each
// hold {"members", "observedGeneration", "reconciledAt", "error"} as JSON.
//
// The cloud credential is read from --credentials-dir, one file per key, on
// every reconcile. Leader election uses the Lease cloud-controller, so one
// replica works at a time. Health is served on :8081 (/healthz and /readyz);
// metrics are off. The start fails when the adapter has no front-door
// reconciler.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// leaseName is the Lease of the leader election.
const leaseName = "cloud-controller"

// settings are the checked flags and environment of one start.
type settings struct {
	provider     string
	fqdn         string
	region       string
	credsDir     string
	selector     labels.Selector
	routeCronJob *types.NamespacedName
	insecureTLS  string
	namespace    string
	deployment   string
	regionKey    string
	primaryKey   string
	// sweepPeers is --sweep-peer-region-members: false unless the flag says
	// true.
	sweepPeers bool
}

// parseSettings reads the flags and the environment and refuses a start that
// could not reconcile.
func parseSettings(args []string, getenv func(string) string) (settings, error) {
	flags := flag.NewFlagSet("cloud-controller", flag.ContinueOnError)
	provider := flags.String("provider", "", "the name of the cloud adapter")
	fqdn := flags.String("sovereign-fqdn", "", "the Sovereign's domain, which names its load balancers")
	region := flags.String("cloud-region", "", "the cloud region of the load balancers; empty: the region of the credential")
	credsDir := flags.String("credentials-dir", "/etc/catalyst/cloud-credentials", "the directory of the cloud credential, one file per key")
	selector := flags.String("member-selector", "", "the label selector of the member nodes; empty: every node")
	routeCronJob := flags.String("route-cronjob", "", "namespace/name of the CronJob of the route reconciler; empty: start no Job")
	insecureTLS := flags.String("cloud-api-insecure-tls", "", "true or false: whether the cloud API's certificate is left unchecked")
	deployment := flags.String("deployment-id", "", "the Sovereign's deployment id, which names its load balancers")
	regionKey := flags.String("region-key", "", "this region's key (SOVEREIGN_REGION_KEY): its load balancers are the ones the controller converges")
	primaryKey := flags.String("primary-region-key", "", "the primary region's key (SOVEREIGN_PRIMARY_REGION): the primary region's load balancers carry no region code")
	sweepPeers := flags.Bool("sweep-peer-region-members", false, "remove the members of the other regions from this region's load balancers; false: leave every member outside this region's node network")
	if err := flags.Parse(args); err != nil {
		return settings{}, err
	}
	if flags.NArg() > 0 {
		return settings{}, fmt.Errorf("unexpected arguments %q", flags.Args())
	}
	s := settings{
		provider:    strings.TrimSpace(*provider),
		fqdn:        strings.TrimSpace(*fqdn),
		region:      strings.TrimSpace(*region),
		credsDir:    *credsDir,
		insecureTLS: *insecureTLS,
		namespace:   strings.TrimSpace(getenv("POD_NAMESPACE")),
		deployment:  strings.TrimSpace(*deployment),
		regionKey:   strings.TrimSpace(*regionKey),
		primaryKey:  strings.TrimSpace(*primaryKey),
		sweepPeers:  *sweepPeers,
	}
	switch {
	case s.provider == "":
		return settings{}, fmt.Errorf("--provider is required")
	case s.fqdn == "":
		return settings{}, fmt.Errorf("--sovereign-fqdn is required")
	case s.deployment == "":
		return settings{}, fmt.Errorf("--deployment-id is required")
	case s.regionKey == "":
		return settings{}, fmt.Errorf("--region-key is required")
	case s.primaryKey == "":
		return settings{}, fmt.Errorf("--primary-region-key is required")
	case s.credsDir == "":
		return settings{}, fmt.Errorf("--credentials-dir is required")
	case s.insecureTLS != "true" && s.insecureTLS != "false":
		return settings{}, fmt.Errorf("--cloud-api-insecure-tls %q is not true or false", s.insecureTLS)
	case s.namespace == "":
		return settings{}, fmt.Errorf("the environment variable POD_NAMESPACE is required")
	}
	sel, err := labels.Parse(*selector)
	if err != nil {
		return settings{}, fmt.Errorf("--member-selector %q: %w", *selector, err)
	}
	s.selector = sel
	if *routeCronJob != "" {
		ns, name, ok := strings.Cut(*routeCronJob, "/")
		if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
			return settings{}, fmt.Errorf("--route-cronjob %q is not namespace/name", *routeCronJob)
		}
		s.routeCronJob = &types.NamespacedName{Namespace: ns, Name: name}
	}
	return s, nil
}

// frontDoors returns the front-door reconciler of the adapter, or an error
// when the adapter is unknown or has none.
func frontDoors(provider string) (providers.FrontDoorReconciler, error) {
	doors, ok, err := providers.As[providers.FrontDoorReconciler](provider)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("the adapter %q has no front-door reconciler", provider)
	}
	return doors, nil
}

// reconciler builds the node reconciler from the settings: c is the manager's
// cached client, live its API reader.
func (s settings) reconciler(c client.Client, live client.Reader, doors providers.FrontDoorReconciler) *Reconciler {
	return &Reconciler{
		Client:           c,
		Nodes:            c,
		Live:             live,
		Doors:            doors,
		Selector:         s.selector,
		CredentialsDir:   s.credsDir,
		InsecureTLS:      s.insecureTLS,
		SovereignFQDN:    s.fqdn,
		CloudRegion:      s.region,
		DeploymentID:     s.deployment,
		RegionKey:        s.regionKey,
		PrimaryRegionKey: s.primaryKey,
		Namespace:        s.namespace,
		RouteCronJob:     s.routeCronJob,
		// The default leaves the other regions' members (make before break).
		SweepPeerRegionMembers: s.sweepPeers,
		Now:                    time.Now,
	}
}

func run(args []string) error {
	s, err := parseSettings(args, os.Getenv)
	if err != nil {
		return err
	}
	doors, err := frontDoors(s.provider)
	if err != nil {
		return err
	}
	if _, err := readCredentials(s.credsDir); err != nil {
		return err
	}
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		LeaderElection:          true,
		LeaderElectionID:        leaseName,
		LeaderElectionNamespace: s.namespace,
		HealthProbeBindAddress:  ":8081",
		Metrics:                 metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		return err
	}
	r := s.reconciler(mgr.GetClient(), mgr.GetAPIReader(), doors)
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the node controller: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cloud-controller:", err)
		os.Exit(1)
	}
}
