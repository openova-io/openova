package main

// The index process:
//
//	cortex index --database-dir <folder> --embed-alias <alias> --embed-dimensions <64..4096>
//	    --originals-dir <folder> [--namespace <namespace>] [--definitions-configmap cortex-definitions]
//	    [--model-gateway-url <address>] [--model-key-file <file>] [--health-listen :9090]
//
// It applies the store's migrations, connects with the role cortex_index, runs the definitions
// loader on the ConfigMap --definitions-configmap of --namespace (default: the service account's
// namespace) and runs the index, delete and sync jobs. On --health-listen, which no route
// publishes, it serves GET /healthz, GET /readyz and GET /metrics. With --fetch-image it runs
// the sync jobs' fetch Jobs and serves, on --results-listen, which only the network policies of
// the fetch Jobs and of the schedule pods reach, two internal routes: the fetch Jobs' result
// route and the schedule route that a source's CronJob calls to start its sync. Both check each
// call's token against the cluster's key set (--fetch-issuer). Shared flags and exit codes are
// those of the query process.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/definitions"
	"github.com/openova-io/openova/products/cortex/internal/gateway"
	"github.com/openova-io/openova/products/cortex/internal/httpapi"
	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/jobs"
	"github.com/openova-io/openova/products/cortex/internal/parse"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// namespaceFile holds the namespace of the pod's service account.
const namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// indexDB is the store the index process writes; *store.Postgres is one.
type indexDB interface {
	definitions.Applier
	ingest.IndexStore
	jobs.Queue
	httpapi.RunStore
	httpapi.SyncStarter
	BeginRun(ctx context.Context, id, jobName string, within time.Duration) (bool, error)
	Ping(ctx context.Context) error
	Close()
}

func openIndex(ctx context.Context, url string, dimensions int) (indexDB, error) {
	if _, err := store.Migrate(ctx, url, dimensions); err != nil {
		return nil, err
	}
	return store.Open(ctx, url, store.RoleIndex, dimensions)
}

func inCluster() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

func runIndex(ctx context.Context, log *slog.Logger, args []string, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("cortex index", flag.ContinueOnError)
	fs.SetOutput(stderr)
	healthListen := fs.String("health-listen", ":9090", "address of /healthz and /readyz")
	dbDir := fs.String("database-dir", "", "folder of the database binding (contract postgres v1)")
	embedAlias := fs.String("embed-alias", "", "gateway alias for embeddings")
	dims := fs.Int("embed-dimensions", 0, "vector length of the embedding alias, 64 to 4096")
	gatewayURL := fs.String("model-gateway-url", gateway.DefaultBaseURL, "address of the model gateway")
	keyFile := fs.String("model-key-file", gateway.DefaultKeyFile, "file that holds the virtual key of the gateway")
	originals := fs.String("originals-dir", "", "folder of the originals bucket's binding")
	namespace := fs.String("namespace", "", "namespace of the definitions ConfigMap; empty: that of the service account")
	configMap := fs.String("definitions-configmap", definitions.ConfigMapName, "name of the definitions ConfigMap")
	resultsListen := fs.String("results-listen", ":9091", "address of the fetch Jobs' result route")
	release := fs.String("release", "", "the Helm release: the prefix of the fetch Jobs and CronJobs, and of their service accounts")
	fetchImage := fs.String("fetch-image", "", "image of the fetch Jobs; empty: no source is fetched")
	resultsURL := fs.String("fetch-results-url", "", "address of the result route as the fetch Jobs call it")
	issuer := fs.String("fetch-issuer", "https://kubernetes.default.svc.cluster.local", "issuer of the cluster's service account tokens")
	deadline := fs.Duration("fetch-deadline", 10*time.Minute, "run time of a fetch Job")
	maxItems := fs.Int("fetch-max-items", 2000, "items of one fetch")
	maxItemBytes := fs.Int64("fetch-max-item-bytes", 1<<20, "bytes of one fetched item")
	maxBytes := fs.Int64("fetch-max-bytes", 64<<20, "bytes one fetch reads from the remote")
	cidrs := fs.String("fetch-cluster-cidrs", "", "comma-separated pod and service ranges a fetch refuses")
	cpu := fs.String("fetch-cpu", "500m", "CPU limit of a fetch Job")
	memory := fs.String("fetch-memory", "256Mi", "memory limit of a fetch Job")
	pullSecrets := fs.String("fetch-pull-secrets", "", "comma-separated image pull secrets of the fetch Jobs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var results *httpapi.Results
	var schedule *httpapi.Schedule
	start := func() (indexDB, *definitions.Loader, *jobs.Worker, error) {
		switch {
		case fs.NArg() != 0:
			return nil, nil, nil, fmt.Errorf("unexpected arguments %q", fs.Args())
		case *dbDir == "" || *embedAlias == "" || *originals == "":
			return nil, nil, nil, errors.New("--database-dir, --embed-alias and --originals-dir are required")
		case *dims < 64 || *dims > 4096:
			return nil, nil, nil, fmt.Errorf("--embed-dimensions %d is not between 64 and 4096", *dims)
		case *fetchImage != "" && (*release == "" || *resultsURL == ""):
			return nil, nil, nil, errors.New("--fetch-image needs --release and --fetch-results-url")
		case *maxItems < 1 || *maxItemBytes < 1 || *maxBytes < 1 || *deadline < time.Minute:
			return nil, nil, nil, errors.New("the fetch limits must be positive and the deadline at least a minute")
		}
		if *namespace == "" {
			b, err := os.ReadFile(namespaceFile)
			if err != nil || strings.TrimSpace(string(b)) == "" {
				return nil, nil, nil, errors.New("--namespace is empty and the service account's namespace cannot be read")
			}
			*namespace = strings.TrimSpace(string(b))
		}
		dbURL, err := store.ConnString(*dbDir, "cortex-index")
		if err != nil {
			return nil, nil, nil, err
		}
		gw, err := gateway.New(*gatewayURL, *keyFile, &http.Client{Timeout: 5 * time.Minute})
		if err != nil {
			return nil, nil, nil, err
		}
		bucket, err := openBucket(d, *originals)
		if err != nil {
			return nil, nil, nil, err
		}
		kube := d.kube
		if kube == nil {
			kube = inCluster
		}
		kc, err := kube()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the cluster cannot be reached: %w", err)
		}
		open := d.openIndex
		if open == nil {
			open = openIndex
		}
		db, err := open(ctx, dbURL, *dims)
		if err != nil {
			return nil, nil, nil, err
		}
		loader := definitions.NewLoader(kc, *namespace, *configMap, db, func(format string, a ...any) { log.Info(fmt.Sprintf(format, a...)) })
		indexer := &ingest.Indexer{Store: db, Objects: bucket, Parser: parse.Text{}, Embedder: gw.Embedder(*embedAlias, *dims)}
		limits := connector.Limits{MaxItems: *maxItems, MaxItemBytes: *maxItemBytes, MaxBytes: *maxBytes}
		fetch := &fetchJobs{Kube: kc, Runs: db, Namespace: *namespace, Release: *release, Image: *fetchImage,
			PullSecrets: list(*pullSecrets), ResultsURL: *resultsURL, Deadline: *deadline, Limits: limits,
			CIDRs: list(*cidrs), CPU: *cpu, Memory: *memory, Log: log}
		if *fetchImage != "" {
			keys := d.keys
			if keys == nil {
				keys = clusterKeys(kc)
			}
			checker, err := auth.New(auth.Config{Issuer: *issuer, Keys: keys})
			if err != nil {
				db.Close()
				return nil, nil, nil, err
			}
			results = &httpapi.Results{Auth: checker, Runs: db, Objects: bucket, MaxItems: *maxItems, MaxItemBytes: *maxItemBytes,
				Subject: "system:serviceaccount:" + *namespace + ":" + *release + "-fetch", Log: log}
			schedule = &httpapi.Schedule{Auth: checker, Syncs: db, Prefix: *release + "-sync-",
				Subject: "system:serviceaccount:" + *namespace + ":" + *release + "-schedule", Log: log}
		}
		handle := func(ctx context.Context, j store.Job) error {
			if j.Kind == "sync" {
				return fetch.Handle(ctx, j)
			}
			return indexer.Handle(ctx, j)
		}
		return db, loader, &jobs.Worker{Queue: db, Handle: handle, Log: log}, nil
	}
	db, loader, worker, err := start()
	if err != nil {
		log.Error("cortex index cannot start", "error", err.Error())
		return 2
	}
	defer db.Close()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *healthListen)
	if err != nil {
		log.Error("cortex index cannot listen", "error", err.Error())
		return 2
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		if err := loader.Run(work); err != nil {
			log.Error("the definitions loader stopped", "error", err.Error())
		}
	}()
	go func() { _ = worker.Run(work) }()
	// The health paths are those of the query process; the index process has no public route.
	hc := httpapi.Config{Ready: db.Ping, Log: log}
	if results != nil {
		hc.Metrics = func(w io.Writer) {
			results.WriteMetrics(w)
			schedule.WriteMetrics(w)
		}
	}
	srv := &http.Server{Handler: httpapi.New(hc).Health(), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 2)
	go func() { errs <- srv.Serve(ln) }()
	var resultsAddr net.Addr
	if results != nil {
		rln, err := lc.Listen(ctx, "tcp", *resultsListen)
		if err != nil {
			log.Error("cortex index cannot listen", "error", err.Error())
			return 2
		}
		internal := http.NewServeMux()
		internal.Handle("POST "+httpapi.ResultsPath, results.Handler())
		internal.Handle("POST "+httpapi.SchedulePath, schedule.Handler())
		rsrv := &http.Server{Handler: internal, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute}
		go func() { errs <- rsrv.Serve(rln) }()
		defer func() { _ = rsrv.Close() }()
		resultsAddr = rln.Addr()
	}
	if d.listening != nil {
		d.listening(resultsAddr, ln.Addr())
	}
	log.Info("cortex index serves", "health", ln.Addr().String(), "fetch", results != nil)
	code := 0
	select {
	case <-ctx.Done():
	case err := <-errs:
		log.Error("a listener failed", "error", err.Error())
		code = 1
	}
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
	defer cancel()
	_ = srv.Shutdown(grace)
	return code
}

// list splits a comma-separated flag into its non-empty items.
func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// clusterKeys reads the key set of the cluster's service account tokens from the API server.
func clusterKeys(kc kubernetes.Interface) auth.KeySource {
	return func(ctx context.Context) ([]byte, error) {
		rc := kc.Discovery().RESTClient()
		if rc == nil {
			return nil, errors.New("the cluster's key set cannot be read")
		}
		return rc.Get().AbsPath("/openid/v1/jwks").DoRaw(ctx)
	}
}
