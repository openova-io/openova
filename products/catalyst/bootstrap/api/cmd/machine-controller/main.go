// machine-controller runs the controllers of the machine plane in one process.
//
// Flag --controllers names the controllers to run, comma-separated. "inventory" reads
// every MachineSource and keeps one Machine object per machine the source lists.
// "join-tokens" makes, renews and takes back every token a machine joins the region's
// cluster with that ends: the one of the node pools with bounds and the one of an
// enrolled machine. It has an account of its own, which alone may make such tokens.
// "operations" creates the MachineRuns of every ScanPolicy's schedule and brings each
// run to its end with one machine-runner Job per target; it needs the flags
// --job-namespace, --runner-image, --evidence-endpoint, --evidence-region and
// --evidence-bucket, and reads the evidence bucket with the object-storage binding
// mounted at /var/run/secrets/evidence-store. At each time of --rematch-schedule it
// creates one rematch run per ScanPolicy with the profile vulnerability; the match Jobs
// fetch the vulnerability database from --vulnerability-db-repository, or from Trivy's
// own repositories when that flag is empty. With --nats-url it reads the phases of migrated
// machines from the stream CATALYST_ORG, and a machine under migration gets no Job; until
// that stream is read, no Job starts at all. Leader election uses the Lease
// machine-controller-<names> in the namespace of the pod, so that one replica works at a
// time. Health is served on :8081 (/healthz and /readyz); metrics are off. "inventory"
// also serves the version of the published SSH access key on :8082, the channel of the
// Plan node-ssh-trust.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/inventory"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// known lists the controllers this binary can run.
var known = map[string]bool{"inventory": true, "operations": true, "join-tokens": true}

// parseControllers reads the value of --controllers: one or more known names,
// comma-separated, each at most once. It returns them sorted.
func parseControllers(value string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		switch {
		case name == "":
			return nil, fmt.Errorf("--controllers %q: a name is empty", value)
		case !known[name]:
			return nil, fmt.Errorf("--controllers %q: %q is not a controller of this binary (known: inventory, join-tokens, operations)", value, name)
		case seen[name]:
			return nil, fmt.Errorf("--controllers %q: %q is named twice", value, name)
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// checkSettings refuses the settings of the operations controller when a required flag
// is empty, the endpoint is neither https nor http of a service of the cluster
// (runner.CheckEndpoint), or the retention is not above zero.
func checkSettings(s operations.Settings) error {
	for _, f := range [][2]string{
		{"--job-namespace", s.JobNamespace}, {"--runner-image", s.RunnerImage}, {"--evidence-endpoint", s.EvidenceEndpoint},
		{"--evidence-region", s.EvidenceRegion}, {"--evidence-bucket", s.EvidenceBucket},
	} {
		if f[1] == "" {
			return fmt.Errorf("the controller operations needs %s", f[0])
		}
	}
	if _, err := runner.CheckEndpoint(s.EvidenceEndpoint); err != nil {
		return fmt.Errorf("--evidence-endpoint %q %w", s.EvidenceEndpoint, err)
	}
	if s.Retention <= 0 {
		return fmt.Errorf("--runs-retention must be above zero")
	}
	if s.VulnerabilityDB != "" && !runner.ValidRepository(s.VulnerabilityDB) {
		return fmt.Errorf("--vulnerability-db-repository %q is not an OCI repository such as registry.example/trivy-db:2", s.VulnerabilityDB)
	}
	return nil
}

// parseRematch reads --rematch-schedule: a five-field cron expression in UTC that has a
// time in the next five years.
func parseRematch(text string, now time.Time) (operations.Schedule, error) {
	sched, err := operations.ParseSchedule(text)
	if err == nil && sched.Next(now).IsZero() {
		err = fmt.Errorf("schedule %q has no time in the next five years", text)
	}
	if err != nil {
		return operations.Schedule{}, fmt.Errorf("--rematch-schedule: %w", err)
	}
	return sched, nil
}

// controllerFlags are the settings run reads from its arguments.
type controllerFlags struct {
	names          []string            // the controllers to run
	ops            operations.Settings // the settings of the operations controllers
	rematch        operations.Schedule // when the daily rematch runs are created
	rematchText    string              // the same, as given
	withOperations bool                // whether the operations controllers run
	hostedRewrites string              // the rewrites of the registries the Sovereign hosts, for a joined machine
}

// parseFlags reads run's arguments and checks them, the rematch schedule against now; with
// the operations controllers it also builds their hold of machines under migration.
func parseFlags(args []string, now time.Time) (controllerFlags, error) {
	flags := flag.NewFlagSet("machine-controller", flag.ContinueOnError)
	value := flags.String("controllers", "", "controllers to run, comma-separated; known: inventory, join-tokens, operations")
	var s operations.Settings
	flags.StringVar(&s.JobNamespace, "job-namespace", "", "operations: the namespace of the runner Jobs, the controller's own")
	flags.StringVar(&s.RunnerImage, "runner-image", "", "operations: the machine-runner image, by digest")
	flags.StringVar(&s.EvidenceEndpoint, "evidence-endpoint", "", "operations: the S3 endpoint of the evidence bucket, https://host[:port], or http:// for a host that ends in .svc or .svc.cluster.local")
	flags.StringVar(&s.EvidenceRegion, "evidence-region", "", "operations: the region of the evidence endpoint")
	flags.StringVar(&s.EvidenceBucket, "evidence-bucket", "", "operations: the evidence bucket")
	flags.DurationVar(&s.Retention, "runs-retention", 720*time.Hour, "operations: how long a finished MachineRun is kept")
	flags.StringVar(&s.VulnerabilityDB, "vulnerability-db-repository", "", "operations: the OCI repository of the vulnerability database; empty: Trivy's own repositories")
	rematchText := flags.String("rematch-schedule", operations.DefaultRematchSchedule, "operations: when the daily rematch runs are created, five-field cron in UTC")
	flags.StringVar(&s.OpenBaoAddress, "openbao-address", "", "the address of OpenBao, for the SSH CA (inventory, operations) and the join secret of an enrolled machine (join-tokens); empty: no first-boot trust (the ConfigMap machine-access holds no key) and no runs over SSH")
	flags.BoolVar(&s.TestingEnabled, "testing-enabled", false, "operations: whether test runs may start Jobs; off: every test run is refused with testing-disabled")
	natsURL := flags.String("nats-url", "", "operations: the NATS server whose stream CATALYST_ORG carries "+operations.MigrationSubject+"; a machine under migration gets no Job; empty: none is held")
	hostedRewrites := flags.String("hosted-rewrites", "", "operations: the rewrites of the registries the Sovereign hosts itself, a JSON object from a registry name to its rules, as its nodes get them; for a machine that joins as a worker")
	if err := flags.Parse(args); err != nil {
		return controllerFlags{}, err
	}
	if s.OpenBaoAddress != "" {
		if _, err := runner.CheckEndpoint(s.OpenBaoAddress); err != nil {
			return controllerFlags{}, fmt.Errorf("--openbao-address %q %w", s.OpenBaoAddress, err)
		}
	}
	names, err := parseControllers(*value)
	if err != nil {
		return controllerFlags{}, err
	}
	f := controllerFlags{names: names, rematchText: *rematchText, hostedRewrites: *hostedRewrites}
	for _, name := range names {
		f.withOperations = f.withOperations || name == "operations"
	}
	if f.withOperations {
		if err := checkSettings(s); err != nil {
			return controllerFlags{}, err
		}
		if f.rematch, err = parseRematch(*rematchText, now); err != nil {
			return controllerFlags{}, err
		}
		// ctrl.Log delegates to the logger run sets next, so the hold's logger may be made now.
		if s.Migration, err = migrationHold(*natsURL); err != nil {
			return controllerFlags{}, err
		}
	}
	f.ops = s
	return f, nil
}

func run(args []string) error {
	f, err := parseFlags(args, time.Now())
	if err != nil {
		return err
	}
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	names, s, withOperations := f.names, f.ops, f.withOperations

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	options := ctrl.Options{
		Scheme:                 scheme,
		LeaderElection:         true,
		LeaderElectionID:       "machine-controller-" + strings.Join(names, "-"),
		HealthProbeBindAddress: ":8081",
		Metrics:                metricsserver.Options{BindAddress: "0"},
	}
	if withOperations {
		// The controller may read Jobs in its own namespace only, so the Job watch is held to it.
		options.Cache = cache.Options{ByObject: map[client.Object]cache.ByObject{
			&batchv1.Job{}: {Namespaces: map[string]cache.Config{s.JobNamespace: {}}},
		}}
	}
	if len(names) == 1 && names[0] == "join-tokens" {
		// Its account may read in this one namespace only.
		options.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{jointoken.Namespace: {}}}
	}
	mgr, err := ctrl.NewManager(cfg, options)
	if err != nil {
		return err
	}
	for _, name := range names {
		switch name {
		case "inventory":
			r := &inventory.Reconciler{Client: mgr.GetClient(), Reader: mgr.GetClient()}
			if err := r.SetupWithManager(mgr); err != nil {
				return fmt.Errorf("set up the inventory controller: %w", err)
			}
			// Always: the virtual-machine Compositions read the ConfigMap it writes, which
			// holds no key without OpenBao.
			publisher := &inventory.AccessPublisher{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), OpenBao: s.OpenBaoAddress}
			if err := mgr.Add(publisher); err != nil {
				return fmt.Errorf("set up the SSH access publisher: %w", err)
			}
			if err := mgr.Add(&inventory.AccessChannel{Reader: mgr.GetAPIReader()}); err != nil {
				return fmt.Errorf("set up the channels of the Plans: %w", err)
			}
		case "operations":
			if err := setupOperations(mgr, f); err != nil {
				return err
			}
		case "join-tokens":
			if err := setupJoinTokens(mgr, s.OpenBaoAddress); err != nil {
				return err
			}
		}
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

// enrolRole is the OpenBao role the controller logs in with to erase the one-time
// credential of an enrol run; its policy deletes those paths and reads none.
const enrolRole = "machine-controller"

// enrolEraser is the OpenBao client that erases the credential of an enrol run once the run
// ends. It logs in as enrolRole with the token projected at modelkeys.TokenFile. Without an
// OpenBao address there is none: no enrol run starts, and one that ended is kept with an error.
func enrolEraser(addr string) operations.Eraser {
	if addr == "" {
		return nil
	}
	b := modelkeys.NewBao(addr)
	b.Role = enrolRole
	return b
}

// joinRole is the OpenBao role join-tokens logs in with: its policy writes and
// destroys the join secrets of enrolled machines and reads none.
const joinRole = "machine-join-tokens"

// setupJoinTokens registers the two makers of join tokens with the manager.
func setupJoinTokens(mgr ctrl.Manager, openBao string) error {
	maker := jointoken.Cluster{Client: mgr.GetClient(), CA: func() ([]byte, error) { return os.ReadFile(jointoken.CAFile) }}
	events := mgr.GetEventRecorderFor("join-tokens") //nolint:staticcheck // SA1019: the events API of the cluster's controllers, as the other ones of the platform
	if err := mgr.Add(&jointoken.Pools{Cluster: maker, Reader: mgr.GetAPIReader(), Events: events}); err != nil {
		return fmt.Errorf("set up the join token of the node pools: %w", err)
	}
	workers := &jointoken.Workers{Cluster: maker, Events: events}
	if openBao != "" {
		vault := modelkeys.NewBao(openBao)
		vault.Role = joinRole
		workers.Vault = vault
	}
	if err := workers.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the join tokens of enrolled machines: %w", err)
	}
	return nil
}

// migrationHold is the hold of machines under migration read from the NATS server natsURL
// (--nats-url): nats:// or tls:// with a host. Empty: none.
func migrationHold(natsURL string) (*operations.MigrationHold, error) {
	if natsURL == "" {
		return nil, nil
	}
	u, err := url.Parse(natsURL)
	if err != nil || (u.Scheme != "nats" && u.Scheme != "tls") || u.Host == "" {
		return nil, fmt.Errorf("--nats-url %q is not nats://host:port or tls://host:port", natsURL)
	}
	return &operations.MigrationHold{URL: natsURL, Log: ctrl.Log.WithName("migration-hold")}, nil
}

// setupOperations registers the controllers of "operations" with the manager: the hold of
// machines under migration, the scan schedule, the machine-created trigger, the run
// controllers of scans, patches and tests, the TestScope, PatchPolicy and MaintenanceWindow
// controllers, and the rematch timer.
func setupOperations(mgr ctrl.Manager, f controllerFlags) error {
	s := f.ops
	if s.Migration != nil {
		if err := mgr.Add(s.Migration); err != nil {
			return fmt.Errorf("set up the hold of machines under migration: %w", err)
		}
	}
	scheduler := &operations.Scheduler{Client: mgr.GetClient()}
	if err := scheduler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the scan schedule controller: %w", err)
	}
	if err := (&operations.Trigger{Client: mgr.GetClient(), Retention: s.Retention}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the machine-created trigger: %w", err)
	}
	store := operations.BucketStore{Endpoint: s.EvidenceEndpoint, Region: s.EvidenceRegion, Bucket: s.EvidenceBucket, BindingDir: operations.EvidenceMountPath}
	runs := &operations.RunReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Store: store, Settings: s, Eraser: enrolEraser(s.OpenBaoAddress)}
	if err := runs.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the machine run controller: %w", err)
	}
	if err := (&operations.PatchRunReconciler{RunReconciler: runs}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the patch run controller: %w", err)
	}
	// Always, also with testing off: the test run controller is what refuses a test run then.
	if err := (&operations.TestRunReconciler{RunReconciler: runs}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the test run controller: %w", err)
	}
	// The scope's own status, also when it has no run: a kill is recorded and Ready kept true.
	if err := (&operations.TestScopeReconciler{RunReconciler: runs}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the test scope controller: %w", err)
	}
	if err := (&operations.WorkerReconciler{RunReconciler: runs, HostedRewrites: []byte(f.hostedRewrites)}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the worker controller: %w", err)
	}
	if err := (&operations.PatchPolicyReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the patch policy controller: %w", err)
	}
	if err := (&operations.MaintenanceWindowReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the maintenance window controller: %w", err)
	}
	if err := mgr.Add(&operations.Rematcher{Client: mgr.GetClient(), Schedule: f.rematch, Text: f.rematchText}); err != nil {
		return fmt.Errorf("set up the rematch timer: %w", err)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "machine-controller:", err)
		os.Exit(1)
	}
}
