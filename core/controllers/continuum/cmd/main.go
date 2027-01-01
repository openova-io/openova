// Command continuum-controller — ADR-0015 D8.
//
// Continuum is reduced to three things, and runs in EVERY region:
//
//   - the cross-region lease (a file in Git, compare-and-swapped through the
//     writer Gitea — see internal/transition/lease.go for why Git);
//   - region-loss detection (a peer region whose observations stop answering);
//   - committing the next phase of a topology transition to the per-region
//     Application files (ADR-0015 D1), waiting between phases on the native
//     status of CNPG, Flux and the Application (internal/transition).
//
// It serves its own region's native observations read-only on
// OBSERVATIONS_ADDR (GET /v1/observations) for the other regions, behind the
// region-addressable ClusterMesh Service continuum-<region-id>.
//
// Configuration (environment; nothing hardcoded):
//
//	SOVEREIGN_REGION_ID     this region's canonical id (required)
//	SOVEREIGN_REGIONS_JSON  the Sovereign's region registry (pkg/regions)
//	GITEA_API_URL           the WRITER region's Gitea (gitea-<writer-id> over
//	                        ClusterMesh in a follower region)
//	GITEA_TOKEN_FILE        file holding the token with write access to the Org
//	                        repos, read per request (default
//	                        /var/run/continuum/git/token)
//	OBSERVATIONS_ADDR       listen address for /v1/observations (default :8082)
//	PEER_URL_TEMPLATE       peer observation URL, "{region}" substituted
//	                        (default http://continuum-{region}.<ns>.svc.cluster.local:8082)
//	TICK_SECONDS            evaluation interval (default 10)
//	LEASE_TTL_SECONDS       Git lease TTL (default 60)
//	REBOOT_HOLD             "true" (default): hold this region's reboot agent
//	                        (kured) while a transition of the region is in
//	                        progress, and wait for its drains; "false": neither
//	REBOOT_AGENT_NAMESPACE  namespace of kured's DaemonSet (default kube-system)
//	REBOOT_AGENT_DAEMONSET  its name (default kured)
//	REBOOT_HOLD_TTL_SECONDS TTL of the hold: how long it outlives a controller
//	                        that stopped renewing it (default 300)
//	REBOOT_WAIT_SECONDS     bound of a move's wait for a region's reboot agent,
//	                        and of a Failed move's hold of it (default 1200)
//
// The writer lease (ADR-0027), on when WITNESS_URL and SOVEREIGN_FQDN are set:
// one slot <fqdn>/writer on the witness, held by the writer region. The
// Continuum then commits to its own region's Git server, and only while it
// holds the lease (internal/writerlease).
//
//	WITNESS_URL                 the witness's base URL
//	SOVEREIGN_FQDN              names the slot and the fleet repo's directory
//	WITNESS_BEARER_PATH         file holding the witness credential, read per
//	                            request (default /var/run/continuum/witness/bearer)
//	SOVEREIGN_WRITER_REGION_ID  the writer region before the writer value exists
//	AUTO_PROMOTE_ON_REGION_LOSS "true": the survivor commits its own promotion;
//	                            default "false": it reports, and acts once the
//	                            sovereign-admin's commit names it
//	REGION_LOSS_SECONDS         how long the writer must stay unreachable (default 300)
//	WRITER_LEASE_TTL_SECONDS    the lease's TTL (default 60)
//	WRITER_RENEW_SECONDS        its renew interval (default 20)
//	WRITER_REPO_OWNER/NAME/BRANCH  the fleet repo (default openova/sovereign-regions/main)
//	GITEA_LOCAL_URL             this region's Git server (default gitea-http)
//	GITEA_URL_TEMPLATE          another region's, "{region}" substituted
//	                            (default http://gitea-{region}.gitea.svc.cluster.local:3000)
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
	"github.com/openova-io/openova/core/controllers/continuum/internal/drill"
	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/reboot"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/continuum/internal/writerlease"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envSeconds(k string, def time.Duration) time.Duration {
	if v, err := strconv.Atoi(env(k, "")); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

func podNamespace() string {
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return "catalyst-system"
}

// observationServer serves /v1/observations on every replica (not only the
// leader): a peer's read must not depend on which pod holds the in-region
// leader lock.
type observationServer struct {
	addr string
	h    http.Handler
}

func (s observationServer) NeedLeaderElection() bool { return false }

func (s observationServer) Start(ctx context.Context) error {
	srv := &http.Server{Addr: s.addr, Handler: s.h, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// gitToken is the token of Continuum's own robot on the writer's Git server
// (gitwrite.ContinuumRobot). It is a mounted file read per request, not a variable read at start: in a follower region the Secret is
// written after this process has started, and nothing restarts it then.
func gitToken() gitwrite.TokenSource {
	return gitwrite.RobotTokenFile(gitwrite.ContinuumRobot, env("GITEA_TOKEN_FILE", "/var/run/continuum/git/token"))
}

// writerLease builds the writer lease of ADR-0027 when the witness is
// configured (WITNESS_URL and SOVEREIGN_FQDN): the Promoter that holds the
// lease and makes the promotion commit, and the store through which the
// Continuum commits to this region's own Git server only while this region
// holds the lease. Without the witness it returns nil and the Continuum keeps
// the writer Gitea of GITEA_API_URL.
func writerLease(region string, regionIDs []string, peers observe.Peers, log *slog.Logger) (*writerlease.Promoter, controller.Store, error) {
	witness, fqdn := env("WITNESS_URL", ""), env("SOVEREIGN_FQDN", "")
	if witness == "" || fqdn == "" {
		return nil, nil, nil
	}
	tokens := gitToken()
	gitAt := func(url string) (*gitwrite.Client, error) {
		return gitwrite.New(gitwrite.Config{
			BaseURL:     url,
			Tokens:      tokens,
			RobotDomain: "robots." + fqdn,
			HTTPTimeout: 5 * time.Second,
		})
	}
	local, err := gitAt(env("GITEA_LOCAL_URL", "http://gitea-http.gitea.svc.cluster.local:3000"))
	if err != nil {
		return nil, nil, err
	}
	servers := map[string]gitwrite.Writer{region: local}
	tmpl := env("GITEA_URL_TEMPLATE", "http://gitea-{region}.gitea.svc.cluster.local:3000")
	for _, r := range regionIDs {
		if r == region {
			continue
		}
		w, err := gitAt(strings.ReplaceAll(tmpl, "{region}", r))
		if err != nil {
			return nil, nil, err
		}
		servers[r] = w
	}
	bearerPath := env("WITNESS_BEARER_PATH", "/var/run/continuum/witness/bearer")
	holder := &writerlease.Holder{
		Client: writerlease.Client{
			BaseURL: witness,
			// Read per request: a rotated credential takes effect without a restart.
			Auth: func() (string, error) {
				b, err := os.ReadFile(bearerPath) // #nosec G304 -- the path is the mounted witness credential
				if err != nil {
					return "", fmt.Errorf("witness credential: %w", err)
				}
				return strings.TrimSpace(string(b)), nil
			},
			HTTP: &http.Client{Timeout: 5 * time.Second},
		},
		Slot:   fqdn + "/writer",
		Region: region,
		TTL:    envSeconds("WRITER_LEASE_TTL_SECONDS", 60*time.Second),
	}
	p := &writerlease.Promoter{
		Self:    region,
		Default: env("SOVEREIGN_WRITER_REGION_ID", ""),
		Regions: regionIDs,
		FQDN:    fqdn,
		Repo: gitwrite.Repo{
			Owner:  env("WRITER_REPO_OWNER", "openova"),
			Name:   env("WRITER_REPO_NAME", "sovereign-regions"),
			Branch: env("WRITER_REPO_BRANCH", "main"),
		},
		Git:    func(r string) gitwrite.Writer { return servers[r] },
		Holder: holder,
		Reachable: func(ctx context.Context, r string) bool {
			_, _, err := peers.Fetch(ctx, r, nil)
			return err == nil
		},
		Auto:       env("AUTO_PROMOTE_ON_REGION_LOSS", "false") == "true",
		RegionLoss: envSeconds("REGION_LOSS_SECONDS", writerlease.DefaultRegionLoss),
		Interval:   envSeconds("WRITER_RENEW_SECONDS", writerlease.DefaultInterval),
		Log:        log,
	}
	return p, writerlease.Fence{Store: controller.GiteaStore{Writer: local}, Holds: holder.Holds}, nil
}

// lossDrill measures a declared loss with what the writer lease already has:
// the same Git servers, region repository and question to a region.
func lossDrill(p *writerlease.Promoter) *drill.Drill {
	return &drill.Drill{
		Self: p.Self, Default: p.Default, Regions: p.Regions, FQDN: p.FQDN, Repo: p.Repo,
		Git: p.Git, Reachable: p.Reachable, Leads: p.Leads, Log: p.Log,
	}
}

// wire gives the controller what the writer lease knows: the promoted region,
// which region holds the lease at the moment it is asked, which region may
// confirm writes without the other one, and the loss drill.
func wire(c *controller.Controller, p *writerlease.Promoter) {
	c.PromotedFrom, c.GitWriter = p.PromotedFrom, p.Holder.Writer
	c.Rights = p.Rights()
	c.Drill = lossDrill(p).Step
}

func main() {
	var metricsAddr, probeAddr string
	var leaderElect bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", env("METRICS_ADDR", ":8080"), "metrics address")
	flag.StringVar(&probeAddr, "health-probe-bind-address", env("HEALTH_ADDR", ":8081"), "health probe address")
	flag.BoolVar(&leaderElect, "leader-elect", env("LEADER_ELECT", "true") == "true", "in-region leader election between replicas")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	region := env("SOVEREIGN_REGION_ID", "")
	if region == "" {
		fmt.Fprintln(os.Stderr, "SOVEREIGN_REGION_ID is required: Continuum acts per region")
		os.Exit(1)
	}
	reg, err := regions.FromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "region registry: %v\n", err)
		os.Exit(1)
	}
	ns := podNamespace()

	cfg := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          leaderElect,
		LeaderElectionID:        "continuum-controller.openova.io",
		LeaderElectionNamespace: env("LEADER_ELECT_NS", ns),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "manager: %v\n", err)
		os.Exit(1)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dynamic client: %v\n", err)
		os.Exit(1)
	}

	// The reboot agent of this region: a move and a drain take turns.
	var agent *reboot.Agent
	if env("REBOOT_HOLD", "true") == "true" {
		agent = &reboot.Agent{
			Dyn:       dyn,
			Namespace: env("REBOOT_AGENT_NAMESPACE", reboot.DefaultNamespace),
			DaemonSet: env("REBOOT_AGENT_DAEMONSET", reboot.DefaultDaemonSet),
			HolderID:  "continuum-" + region,
			TTL:       envSeconds("REBOOT_HOLD_TTL_SECONDS", reboot.DefaultTTL),
		}
	}
	obs := &observe.Observer{Dyn: dyn, Region: region}
	if agent != nil {
		obs.Reboot = agent
	}
	tmpl := env("PEER_URL_TEMPLATE", "http://continuum-{region}."+ns+".svc.cluster.local:8082")
	peers := observe.Peers{
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		URLFor: func(r string) string { return strings.ReplaceAll(tmpl, "{region}", r) },
	}
	obs.Standbys = peers.Standbys(region, reg.IDs())
	// The commit library writes the leases and the region files. The chart
	// gives this process no Sovereign FQDN, so the e-mail domain of its
	// committer names the region instead.
	writer, err := gitwrite.New(gitwrite.Config{
		BaseURL:     env("GITEA_API_URL", "http://gitea-http.gitea.svc.cluster.local:3000"),
		Tokens:      gitToken(),
		RobotDomain: "robots." + region,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "commit library: %v\n", err)
		os.Exit(1)
	}
	var store controller.Store = controller.GiteaStore{Writer: writer}
	promoter, fenced, err := writerLease(region, reg.IDs(), peers, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "writer lease: %v\n", err)
		os.Exit(1)
	}
	if promoter != nil {
		store = fenced
	}
	c := &controller.Controller{
		Dyn:      dyn,
		Events:   mgr.GetEventRecorderFor("continuum"),
		Store:    store,
		Local:    obs,
		Peers:    peers,
		Region:   region,
		Regions:  reg.IDs(),
		Tick:     envSeconds("TICK_SECONDS", controller.DefaultTick),
		LeaseTTL: envSeconds("LEASE_TTL_SECONDS", controller.DefaultLeaseTTL),
		Log:      log,

		RebootWait: envSeconds("REBOOT_WAIT_SECONDS", transition.DefaultRebootWait),
		GitRegion:  env("GIT_WRITER_REGION_ID", ""),
	}
	if agent != nil {
		c.Reboot = agent
	}
	if promoter != nil {
		wire(c, promoter)
		if err := mgr.Add(manager.RunnableFunc(promoter.Run)); err != nil {
			fmt.Fprintf(os.Stderr, "add writer lease: %v\n", err)
			os.Exit(1)
		}
	}
	if err := mgr.Add(manager.RunnableFunc(c.Start)); err != nil {
		fmt.Fprintf(os.Stderr, "add controller: %v\n", err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/observations", observe.Handler(obs))
	mux.Handle("/v1/clusters", observe.ClusterHandler(obs))
	mux.Handle("/v1/serving", observe.ServingHandler(obs))
	if err := mgr.Add(observationServer{addr: env("OBSERVATIONS_ADDR", ":8082"), h: mux}); err != nil {
		fmt.Fprintf(os.Stderr, "add observation server: %v\n", err)
		os.Exit(1)
	}
	_ = mgr.AddHealthzCheck("healthz", healthz.Ping)
	_ = mgr.AddReadyzCheck("readyz", healthz.Ping)

	log.Info("continuum starting", "region", region, "regions", reg.IDs(), "peerURL", tmpl, "writerLease", promoter != nil)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		fmt.Fprintf(os.Stderr, "manager: %v\n", err)
		os.Exit(1)
	}
}
