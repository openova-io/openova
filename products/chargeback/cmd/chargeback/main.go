// chargeback is the standalone chargeback service (ADR-0014, EPIC #6723):
// customers, cloud cost sources, the usage ledger, price books, rating and
// statements, served as a JSON API with an embedded UI.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/api"
	"github.com/openova-io/openova/products/chargeback/internal/budget"
	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/collections"
	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/focusfile"
	"github.com/openova-io/openova/products/chargeback/internal/collector/huawei"
	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/commercial/external"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/mail"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/notify"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/report"
	"github.com/openova-io/openova/products/chargeback/internal/rollup"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/spendlimit"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/ui"
)

// version is stamped by the build (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("configuration", "error", err)
		os.Exit(2)
	}
	keys, err := crypto.NewKeyring(cfg.EncryptionKeyB64)
	if err != nil {
		slog.Error("APP_ENCRYPTION_KEY must be a base64-encoded 32-byte key", "error", err)
		os.Exit(2)
	}
	if len(cfg.OperatorEmails) == 0 {
		slog.Warn("OPERATOR_EMAILS is empty: nobody can sign in as operator")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, closeDB, err := openDatabase(ctx, cfg)
	if err != nil {
		slog.Error("connect to PostgreSQL", "error", err)
		os.Exit(1)
	}
	defer closeDB()
	st := store.New(db)
	migCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	err = st.Migrate(migCtx)
	cancel()
	if err != nil {
		slog.Error("migrate", "error", err)
		os.Exit(1)
	}
	slog.Info("database ready")
	// DESIGN.md §20 — the daily cost rollup. The switch governs the READ as
	// well as the build: with it off every window is rated over the hourly
	// usage_records instead. The answers are the same either way; §20.8
	// measures what the cache is worth.
	st.SetCostRollupEnabled(cfg.CostRollupEnabled)
	st.SetPackageIncludedLines(cfg.PackageIncludedLines)
	// Under WALLET_PROVIDER=commerce an Organization's one store of credit
	// is its wallet in billing: the store refuses any payment that would
	// leave it credit here, or hand it money back (postAccountCreditTx).
	st.SetWalletOwnedByCommerce(cfg.WalletProvider == config.WalletCommerce)
	// The adapter decision (openova.Decide) comes before the offer: an engine
	// without packages on a cluster adopts the offer the cluster holds.
	restCfg, restErr := rest.InClusterConfig()
	adapterOn, why := openova.Decide(cfg.Profile, cfg.AdapterEnabled, restErr == nil)
	// BSS-107 — the committed offer. With the adapter on, an engine whose
	// plans book carries no package adopts the offer the commerce-offer
	// ConfigMap holds, once, before the default offer is considered: its next
	// publication follows the cluster's version. An offer that cannot be read
	// or imported never stops the process: the engine starts without
	// packages, records why (not imported), and the watch imports the offer
	// once the cluster holds it. Version 0 is no offer to import: nobody has
	// published yet, and the default offer below is taken.
	//
	// DESIGN.md §22.12 — the default offer. Before the API serves and before
	// the adapter creates the plans book: a plans book with no offer gets the
	// one this binary ships with, once; a database that ever had one, or
	// that already decided, is left exactly as it is. A database error stops
	// the process like a failed migration: the next start finishes the writes.
	if !cfg.DefaultOffer {
		slog.Info("default offer off: DEFAULT_OFFER=false (or PROFILE=operator-central); the plans book stays as a sovereign-admin leaves it")
	}
	if err := settleOffer(ctx, cfg.DefaultOffer, adapterOn, st, func() (kubernetes.Interface, error) { return kubernetes.NewForConfig(restCfg) }); err != nil {
		slog.Error("offer", "error", err)
		os.Exit(1)
	}

	reg := metrics.Default
	client := huawei.NewClient(cfg.HuaweiEndpointTemplate, cfg.HuaweiInsecureTLS, huawei.DefaultTimeout, reg)
	hc := &huawei.Collector{
		Store:           st,
		Client:          client,
		Keys:            keys,
		Metrics:         reg,
		CollectInterval: cfg.CollectInterval,
		CTSInterval:     cfg.CTSPollInterval,
		CESInterval:     cfg.CESInterval,
	}
	// Every source kind is reached through the collector registry: the API
	// verifies, purges and recommends through it and the scheduler below
	// runs each registered kind. Kinds are registered here, once, at start.
	collector.Register(&huawei.Plugin{Collector: hc})
	collector.Register(&focusfile.Plugin{Store: st})
	// BSS-203 — every usage line carries its neutral meter class. Lines
	// written before the column existed get theirs here, before the API
	// serves, from the kind that metered them; a database error stops the
	// process like a failed migration. The hourly housekeeping repeats it for
	// lines an older replica wrote during a rollout.
	classified, err := st.BackfillMeterClass(ctx, meterClass)
	if err != nil {
		slog.Error("meter class backfill", "error", err)
		os.Exit(1)
	}
	slog.Info("meter class backfill", "lines", classified)

	mailer := mail.New(mail.Options{Host: cfg.SMTPHost, Port: cfg.SMTPPort, User: cfg.SMTPUser, Pass: cfg.SMTPPass, From: cfg.SMTPFrom})
	// DESIGN.md §21 — notification management. ONE notifier for the whole
	// process: the API's sign-in codes and invites, the statement
	// notification, and the three background loops below all send through
	// it, so every message the product emits is on the catalogue, obeys the
	// preference rule and lands in the delivery log. Built here rather than
	// left to api.New because the loops need the same instance.
	notifier := &notify.Notifier{Channels: notify.DefaultChannels(mailer), Store: st, Metrics: reg}
	slog.Info("notification channels", "channels", notifier.Channels.Names(), "events", len(notify.Events()), "locales", notify.Locales())
	for _, d := range notifier.Channels.Docs() {
		if !d.Available {
			slog.Warn("notification channel declared but unavailable", "channel", d.Name, "reason", d.Reason)
		}
	}

	deps := api.Deps{
		Store:   st,
		Keys:    keys,
		Mail:    mailer,
		Notify:  notifier,
		Config:  cfg,
		Metrics: reg,
		UI:      api.UIFromDist(ui.Dist),
		Version: version,
	}
	// The payment-gateway seam (DESIGN.md §8). Customers paid by bank
	// transfer or settled as an internal recharge need no registration —
	// nothing external collects for them. A gateway is registered under the
	// gateway_name its customers carry.
	//
	// WALLET_PROVIDER=commerce: the billing service owns the wallet of each
	// order, and an invoice issued for a billed Organization is settled from
	// it through the debit port — registered under "wallet" and under
	// "stripe", the gateway name a synced Organization carries by default.
	settlement, err := settlementRegistry(cfg, adapterOn, reg, func() (dynamic.Interface, error) { return dynamic.NewForConfig(restCfg) })
	if err != nil {
		slog.Error("wallet", "error", err)
		os.Exit(1)
	}
	deps.Settlement = settlement
	slog.Info("payment gateways registered", "gateways", settlement.Gateways())

	// WHO invoices on this Sovereign (DESIGN.md §8.10). The setting lives in
	// billing_settings and defaults to `internal`, so this wiring changes
	// nothing until an operator switches it. In external mode issuing queues
	// the rated bill in the outbox and the deliverer below pushes it out.
	var exporter commercial.Exporter
	if cfg.CommercialExportDir != "" {
		exporter = commercial.NewCSVFileExporter(cfg.CommercialExportDir)
		slog.Info("commercial export enabled", "dir", cfg.CommercialExportDir)
	}
	deps.Commercial = commercial.NewSelector(st, exporter)
	// BSS-302 — this instance reports its usage to its parent, when an
	// operator sets the uplink to push: a daily statement queued in the same
	// outbox, delivered by the same deliverer over https.
	uplink := &federation.Uplink{Store: st, Keys: keys, Notify: func(ctx context.Context, day, detail string) {
		slog.Warn("uplink: the parent closed a day", "day", day, "detail", detail)
		if err := st.Audit(ctx, nil, "system", "billing.uplink.period_closed", map[string]any{"day": day, "detail": detail}); err != nil {
			slog.Warn("audit write failed", "action", "billing.uplink.period_closed", "error", err)
		}
	}}
	deliverer := &commercial.Deliverer{Store: st, Exporter: exporter, Uplink: uplink}
	deps.Deliverer = deliverer
	deps.Uplink = uplink
	// DESIGN.md §9.6 — the platform seam enforcement runs through. Every
	// suspension is recorded and audited whether or not a platform is wired.
	// ENFORCEMENT_TRANSPORT (default events) chooses the client: events
	// records each decision and its event in one transaction while the bus
	// is on, and catalyst-api commits it to the Organization; none enforces
	// nothing at the platform. The engine makes no call to the
	// sovereign-admin API.
	plat := enforcement(cfg, adapterOn, st)
	enforcer := &collections.Enforcer{Store: st, Platform: plat}
	deps.Enforcer = enforcer
	if cfg.CommercialImportSecret != "" {
		deps.Importer = &commercial.Importer{Store: st, Secret: cfg.CommercialImportSecret, Enforcer: enforcer}
		slog.Info("commercial import webhooks enabled")
	}
	// BSS-106 — the offer is published while the bus is on: at start, after
	// every write of the features or a price book (the API), and by a daily tick.
	offers := startOffer(ctx, cfg, adapterOn, st)
	if offers != nil {
		deps.Offer = offers
	}
	handler := api.New(deps)

	// The spend limits (DESIGN.md §22.11) and the budgets (#6867) are
	// evaluated when the ledger is written: the store tells the worker the
	// Sources of every committed usage write, the worker evaluates each
	// customer once per debounce window, and every customer at start and
	// once a day. Registered before the first writer starts.
	evaluations := spendlimit.Evaluations{Budgets: &budget.Evaluator{Store: st, Mail: deps.Mail, Notify: notifier}}
	if oc, ok := plat.(platform.OverageClient); ok {
		evaluations.Limits = &spendlimit.Evaluator{Store: st, Platform: oc, Notify: notifier}
	}
	ledgerWorker := &spendlimit.Worker{Customers: st.SourceCustomers, Evaluate: evaluations.Run}
	st.OnUsageWritten(ledgerWorker.UsageWritten)
	go ledgerWorker.Run(ctx)

	if cfg.CollectorEnabled {
		for _, kind := range collector.Kinds() {
			c, _ := collector.Get(kind)
			go c.Run(ctx)
		}
		slog.Info("collector started", "kinds", collector.Kinds(), "collect_interval", cfg.CollectInterval, "cts_interval", cfg.CTSPollInterval, "ces_interval", cfg.CESInterval, "endpoint_template", cfg.HuaweiEndpointTemplate, "insecure_tls", cfg.HuaweiInsecureTLS)
	} else {
		slog.Info("collector disabled by COLLECTOR_ENABLED=false")
	}
	// DESIGN.md §20 — keep the daily cost rollup current: rebuild every
	// (source, day) partition a usage write has marked, so the Overview's
	// month is read from the aggregated ledger rather than rated over every
	// hourly record (#6926). Stale partitions are served live meanwhile, so
	// this loop can never make a figure wrong — only a page slower.
	if cfg.CostRollupEnabled {
		go (&rollup.Builder{Store: st, Interval: cfg.CostRollupInterval, Metrics: reg}).Run(ctx)
		slog.Info("cost rollup builder started", "interval", cfg.CostRollupInterval)
	} else {
		slog.Info("cost rollup disabled by COST_ROLLUP_ENABLED=false: every window is rated over the hourly ledger")
	}
	go housekeeping(ctx, st, cfg.NotificationRetention)
	go endedRecords(ctx, st, reg, endedRecordsInterval)
	// DESIGN.md §8.10 — drain the commercial outbox: at-least-once delivery of
	// every rated bill queued for the operator's billing system, with backoff.
	// A no-op when the Sovereign invoices internally.
	go deliverer.Run(ctx)
	// BSS-302 — the daily build of the statements to the parent; a no-op
	// while the uplink is off.
	go uplink.Run(ctx)
	// DESIGN.md §9.6 — the daily collections evaluator: reminders on the
	// schedule, the escalation at its age, resumption once settled. A no-op
	// when the external billing system owns collections.
	go (&collections.Evaluator{Store: st, Mail: deps.Mail, Notify: notifier, Enforcer: enforcer, PublicURL: cfg.PublicURL, Owns: deps.Commercial.OwnsCollections}).Run(ctx)
	// DESIGN.md §9.1 — the polling fallback of the import webhooks.
	if cfg.CommercialImportDir != "" && deps.Importer != nil {
		poller := &external.DirectoryPoller{Dir: cfg.CommercialImportDir, Applier: deps.Importer}
		go func() {
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if ok, failed, err := poller.Poll(ctx); err != nil {
						slog.Warn("commercial import poller", "error", err)
					} else if ok+failed > 0 {
						slog.Info("commercial import poller", "applied", ok, "failed", failed)
					}
				}
			}
		}()
		slog.Info("commercial import poller enabled", "dir", cfg.CommercialImportDir)
	}
	// #6867 follow-up — scheduled cost reports: every 5 minutes, mail each
	// due schedule's report for the window its cadence implies (yesterday /
	// last 7 days / last month), record the delivery and advance next_at.
	// First poll one minute after start.
	go (&report.Scheduler{Store: st, Mail: deps.Mail, Notify: notifier, PublicURL: cfg.PublicURL}).Run(ctx)

	// OpenOva adapter (ADR-0014 D2 case 1): Organization → Customer sync,
	// the platform collector and the committed-offer watch, in this same binary. On by default only for
	// the sovereign profile with in-cluster access; ADAPTER_ENABLED
	// overrides (openova.Decide, above). The operator-central profile and every
	// off-cluster run keep the standalone engine untouched (D5 invariant).
	if adapterOn {
		dyn, derr := dynamic.NewForConfig(restCfg)
		clientset, cerr := kubernetes.NewForConfig(restCfg)
		if derr != nil || cerr != nil {
			slog.Error("openova adapter: build Kubernetes clients", "dynamic_error", derr, "clientset_error", cerr)
		} else {
			platform := &openova.PlatformCollector{Client: clientset, Dyn: dyn, Repo: st, Metrics: reg}
			// #6850 — OrgSync tells the collector which Organization carries
			// the platform-overhead line, so the Sovereign's own footprint is
			// metered instead of dropped.
			// BSS-112 — it also keeps the outcome of each entitlement
			// decision: applied when the Organization carries it, the
			// operators told once when it does not 15 minutes on.
			orgSync := newOrgSync(dyn, st, reg, platform, notifier, cfg.OperatorEmails)
			go orgSync.Run(ctx)
			go platform.Run(ctx)
			// BSS-107 — the store learns which published version the
			// cluster holds (committed_at); one left open is reported; an
			// engine that waits for the committed offer imports it here, or
			// takes and publishes its default offer when the cluster holds
			// version 0.
			go (&openova.OfferWatch{Client: clientset, Repo: st, Metrics: reg, Import: importWhenWanted(st, cfg.DefaultOffer, offers)}).Run(ctx)
			slog.Info("openova adapter started", "reason", why)
		}
	} else {
		slog.Info("openova adapter off", "reason", why)
	}
	// BSS-090 — the platform's bus and the relay of the event outbox, only
	// with the adapter on and NATS_URL set: every writer of the outbox sits
	// behind the adapter. Otherwise no connection is opened and no goroutine
	// starts. A bus that is down fails no request: the events wait.
	// BSS-131 — the model usage consumer rides the same condition: the
	// durable consumer of the usage subject books each event once.
	// BSS-125 — a credited wallet settles the open invoices of the
	// Organizations its orders bought, through the collection path.
	consumers := busConsumers(adapterOn, st, settlement, deps.Commercial, func() (dynamic.Interface, error) { return dynamic.NewForConfig(restCfg) })
	stopBus := startBus(ctx, cfg, adapterOn, st, consumers...)
	defer stopBus()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	slog.Info("chargeback listening", "addr", cfg.ListenAddr, "profile", cfg.Profile, "public_url", cfg.PublicURL, "version", version)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server", "error", err)
		os.Exit(1)
	}
	slog.Info("chargeback stopped")
}

// consumer is a durable consumer startBus runs on the bus.
type consumer struct {
	subject, durable string
	handle           func(context.Context, []bus.Message) []int
}

// modelUsageConsumer books the model usage events (BSS-131).
func modelUsageConsumer(st *store.Store) consumer {
	return consumer{subject: openova.ModelUsageSubject, durable: openova.ModelUsageDurable, handle: openova.ModelUsageHandler(st)}
}

// busConsumers is the list of durable consumers startBus runs: the model
// usage consumer always; the wallet credit consumer and the erasure consumer,
// which both answer billing, only with the adapter on (newDyn is called only
// then).
func busConsumers(adapterOn bool, st *store.Store, settlement *settle.Registry, sel *commercial.Selector, newDyn func() (dynamic.Interface, error)) []consumer {
	consumers := []consumer{modelUsageConsumer(st)}
	if adapterOn {
		consumers = append(consumers, walletCreditConsumer(walletCredit(st, settlement, sel, newDyn)), erasureConsumer(st))
	}
	return consumers
}

// erasureConsumer erases a customer from the engine's rows on billing's
// request (BSS-623).
func erasureConsumer(st *store.Store) consumer {
	return consumer{subject: openova.ErasureRequestedSubject, durable: openova.ErasureRequestedDurable, handle: openova.ErasureRequestedHandler(st)}
}

// walletCredit wires the settlement of the open invoices a wallet credit
// reaches (BSS-125), each through the one wallet attempt of the collection
// path. A Kubernetes client that cannot be built leaves the Organizations
// unknown: every credit is then left unacknowledged and waits on the bus.
func walletCredit(st *store.Store, settlement *settle.Registry, sel *commercial.Selector, newDyn func() (dynamic.Interface, error)) *openova.WalletCredit {
	dyn, err := newDyn()
	if err != nil {
		slog.Error("wallet credited: build Kubernetes client; credits wait on the bus", "error", err)
		dyn = nil
	}
	return &openova.WalletCredit{
		Organizations: openova.OrganizationsByOrder{Dyn: dyn},
		Book:          st,
		Route:         settlement,
		Collector:     &commercial.Intents{Store: st, Commercial: sel, Settlement: settlement},
	}
}

// walletCreditConsumer is the durable consumer of the wallet credited subject.
func walletCreditConsumer(w *openova.WalletCredit) consumer {
	return consumer{subject: openova.WalletCreditedSubject, durable: openova.WalletCreditedDurable, handle: openova.WalletCreditedHandler(w)}
}

// startBus connects the bus and starts the relay of the event outbox when
// the adapter is on and NATS_URL is set, and does nothing otherwise: no
// connection, no goroutine. The function it returns stops the relay and
// closes the connection.
func startBus(ctx context.Context, cfg config.Config, adapterOn bool, out bus.Outbox, consumers ...consumer) func() {
	if !busOn(cfg, adapterOn) {
		slog.Info("bus off: the adapter is off or NATS_URL is empty", "adapter", adapterOn, "nats_url_set", cfg.NATSURL != "")
		return func() {}
	}
	b, err := bus.Connect(ctx, bus.Config{URL: cfg.NATSURL, CredsFile: cfg.NATSCredsFile, Source: cfg.EventSource})
	if err != nil {
		slog.Error("bus: no connection; events wait in the outbox", "error", err)
		return func() {}
	}
	relayCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&bus.Relay{Store: out, Bus: b}).Run(relayCtx)
	}()
	slog.Info("bus relay started", "source", cfg.EventSource, "creds_file", cfg.NATSCredsFile != "")
	var subscribed sync.WaitGroup
	for _, c := range consumers {
		subscribed.Add(1)
		go func() {
			defer subscribed.Done()
			_ = b.Subscribe(relayCtx, c.subject, c.durable, c.handle)
		}()
		slog.Info("bus consumer started", "subject", c.subject, "durable", c.durable)
	}
	return func() {
		cancel()
		<-done
		subscribed.Wait()
		b.Close()
	}
}

// housekeeping purges expired sessions, pins and invites hourly.
func housekeeping(ctx context.Context, st *store.Store, notificationRetention time.Duration) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	modelUsageHousekeeping(ctx, st)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := st.PurgeExpired(ctx); err != nil {
				slog.Warn("housekeeping", "error", err)
			}
			// DESIGN.md §21 — the delivery log is kept long enough that
			// "did they get the August invoice" is answerable in December,
			// and no longer.
			if err := st.PurgeNotificationDeliveries(ctx, notificationRetention); err != nil {
				slog.Warn("housekeeping: notification deliveries", "error", err)
			}
			modelUsageHousekeeping(ctx, st)
			if _, err := st.BackfillMeterClass(ctx, meterClass); err != nil {
				slog.Warn("housekeeping: meter class backfill", "error", err)
			}
		}
	}
}

// endedRecordsInterval is the time between two runs of endedRecords: a keeping
// time ends on a day, not at an hour.
const endedRecordsInterval = 24 * time.Hour

// endedRecords deletes, at the start and then once a day, the records an
// erasure kept and whose keeping time is over (BSS-639). Every replica may run
// it: the store changes nothing a second time.
func endedRecords(ctx context.Context, st interface {
	DeleteEndedRecords(ctx context.Context) ([]store.EndedRecords, error)
	ErasuresWithoutEndDay(ctx context.Context) (int64, error)
}, reg *metrics.Registry, interval time.Duration) {
	const runs, runsHelp = "chargeback_ended_records_runs_total", "Daily runs over the records past their keeping time, by result."
	reg.Inc(runs, runsHelp, map[string]string{"result": "failed"}, 0)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		deleted, err := st.DeleteEndedRecords(ctx)
		var total int64
		for _, d := range deleted {
			total += d.Count
			slog.Info("records deleted after their keeping time", "erasure_id", d.ErasureID, "what", d.What, "count", d.Count)
		}
		reg.Inc("chargeback_ended_records_deleted_total", "Records deleted after their keeping time.", nil, float64(total))
		// An erasure from before the daily run names a day in its report, and
		// nothing goes on it: a person has to know.
		older, olderErr := st.ErasuresWithoutEndDay(ctx)
		if older > 0 {
			slog.Warn("erasures answered before the daily run existed: their records do not go by themselves on the day their report names", "erasures", older)
		}
		if err = errors.Join(err, olderErr); err != nil {
			reg.Inc(runs, runsHelp, map[string]string{"result": "failed"}, 1)
			slog.Error("some records past their keeping time could not be deleted; the next run tries again", "deleted", total, "error", err)
		} else {
			reg.Inc(runs, runsHelp, map[string]string{"result": "ok"}, 1)
			slog.Info("daily run over the records past their keeping time", "deleted", total)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// meterClass is the neutral meter class of a usage line of a source of the
// given kind: the registered kind's own table, or, for a kind not registered,
// the engine's class of its own SKUs and otherwise "other".
func meterClass(kind, sku string) string {
	if c, ok := collector.Get(kind); ok {
		return c.ClassOf(sku)
	}
	return cmp.Or(store.PlatformMeterClass(sku), store.MeterClassOther)
}

// modelUsageHousekeeping books the held model usage events whatever cleared
// them since (an Organization synchronised, a source enabled again, the
// time of an event come, a newer mapping), at start and every hour, and
// purges the booked events past their retention (BSS-131).
func modelUsageHousekeeping(ctx context.Context, st *store.Store) {
	openova.RebookModelUsage(ctx, st)
	if _, err := st.PurgeUsageEvents(ctx); err != nil {
		slog.Warn("housekeeping: usage events", "error", err)
	}
}

// settlementRegistry is the registry the process settles through: under
// WALLET_PROVIDER=commerce it carries the wallet debit under "wallet" and
// "stripe" (BillingHook.Register), otherwise no gateway at all. main calls
// it and nothing else, so its test exercises the real wiring.
func settlementRegistry(cfg config.Config, adapterOn bool, reg *metrics.Registry, newDyn func() (dynamic.Interface, error)) (*settle.Registry, error) {
	settlement := settle.NewRegistry()
	wallet, err := walletGateway(cfg, adapterOn, reg, newDyn)
	if err != nil {
		return nil, err
	}
	if wallet != nil {
		wallet.Register(settlement)
		slog.Info("wallet debit enabled: commerce owns the wallet", "url", cfg.BillingHookURL)
	}
	return settlement, nil
}

// walletGateway is the wallet debit when commerce owns the wallet, nil
// otherwise. It names an Organization's order by reading the Organization
// itself, so commerce without the adapter (no cluster access) is refused at
// start rather than leaving every invoice unsettled in silence.
func walletGateway(cfg config.Config, adapterOn bool, reg *metrics.Registry, newDyn func() (dynamic.Interface, error)) (*openova.BillingHook, error) {
	if cfg.WalletProvider != config.WalletCommerce {
		return nil, nil
	}
	if !adapterOn {
		return nil, errors.New("WALLET_PROVIDER is commerce but the OpenOva adapter is off: the wallet debit reads each Organization's order from the cluster")
	}
	dyn, err := newDyn()
	if err != nil {
		return nil, fmt.Errorf("WALLET_PROVIDER is commerce: build the Kubernetes client: %w", err)
	}
	return &openova.BillingHook{URL: cfg.BillingHookURL, BearerFile: cfg.BillingHookBearerFile, Orders: &openova.OrgSync{Dyn: dyn}, Metrics: reg}, nil
}

// busOn is the condition of the bus: the adapter on and NATS_URL set. Every
// writer of the outbox runs only then.
func busOn(cfg config.Config, adapterOn bool) bool { return adapterOn && cfg.NATSURL != "" }

// enforcement is the client every suspension, resumption and overage stop
// runs through (platform.Choose): ENFORCEMENT_TRANSPORT and the bus, each
// decision recorded in decisions.
func enforcement(cfg config.Config, adapterOn bool, decisions platform.DecisionStore) platform.Client {
	plat, why := platform.Choose(platform.Wiring{Transport: cfg.EnforcementTransport, BusOn: busOn(cfg, adapterOn), Decisions: decisions})
	slog.Info(why, "transport", cfg.EnforcementTransport, "client", plat.Name())
	return plat
}

// newOrgSync is the Organization sync of the openova adapter: it keeps the
// customers, the overhead line (pc) and the outcome of each entitlement
// decision in st, and tells the operators through n about a decision not
// applied in time.
func newOrgSync(dyn dynamic.Interface, st *store.Store, reg *metrics.Registry, pc *openova.PlatformCollector, n sender, operators []string) *openova.OrgSync {
	o := &openova.OrgSync{Dyn: dyn, Repo: st, Metrics: reg,
		Decisions: st, NotApplied: decisionNotice(n, operators)}
	if pc != nil {
		o.OverheadSink = pc
	}
	return o
}

// sender sends one notification (notify.Notifier implements it).
type sender interface {
	Send(ctx context.Context, req notify.Request) (notify.Result, error)
}

// decisionNotice is the OrgSync hook that tells the operators about a
// decision the Organization does not carry in time: the event
// entitlement.decision_not_applied, to every address of OPERATOR_EMAILS. It
// fails when it reached none of them, so the claim is released and the next
// sweep tries again — also when OPERATOR_EMAILS holds no address at all.
func decisionNotice(n sender, operators []string) func(context.Context, store.Decision, time.Duration) error {
	return func(ctx context.Context, d store.Decision, wait time.Duration) error {
		if len(operators) == 0 {
			return errors.New("decision not applied: OPERATOR_EMAILS is empty, so no operator was told")
		}
		payload := map[string]any{
			"organization": d.OrgSlug,
			"decision":     d.Decision,
			"decision_id":  d.ID,
			"sequence":     d.Sequence,
			"created":      d.CreatedAt.UTC().Format(time.RFC3339),
			"minutes":      int(wait / time.Minute),
		}
		var errs []error
		reached := 0
		for _, to := range operators {
			// No CustomerID: a message to the operators belongs to no
			// customer, so it stays out of the customer's delivery log.
			res, err := n.Send(ctx, notify.Request{Event: notify.EventDecisionNotApplied, To: to, Payload: payload})
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", to, err))
				continue
			}
			if res.Sent || res.Suppressed {
				reached++
			}
		}
		if reached > 0 {
			return nil
		}
		if len(errs) == 0 {
			return errors.New("decision not applied: no operator was told")
		}
		return fmt.Errorf("decision not applied: no operator was told: %w", errors.Join(errs...))
	}
}

// startOffer starts the publication of the offer (offerpub) when the bus is
// on: once now and then every day at 00:05 UTC (runOffer). It returns the
// publisher the API calls after a write, or nil when the bus is off.
func startOffer(ctx context.Context, cfg config.Config, adapterOn bool, st *store.Store) api.OfferPublisher {
	if !busOn(cfg, adapterOn) {
		return nil
	}
	p := &offerpub.Publisher{Store: st, Seller: offerpub.SellerOf(cfg.EventSource)}
	go runOffer(ctx, p, time.Now)
	slog.Info("offer publication started", "seller", p.Seller)
	return p
}

// settleOffer runs the committed-offer import, then the default offer when
// defaultOn. An engine is in one of four states, decided here: the adapter
// off (no committed offer exists, the default offer is taken as before); the
// adapter on and a published offer read (the one-time import); the adapter on
// and version 0 read (nobody has published: the default offer is taken, and
// startOffer publishes it as version 1); the adapter on and the offer absent
// or unreadable (the engine waits: not imported and why, no package setting,
// no plan price, the default offer stays out with
// store.ErrOfferImportPending, the watch settles it when the offer appears).
// It returns only an error the engine cannot start without: the database, or
// the default offer's own file.
func settleOffer(ctx context.Context, defaultOn, adapterOn bool, st *store.Store, newClient func() (kubernetes.Interface, error)) error {
	unpublished, err := adoptCommittedOffer(ctx, adapterOn, st, newClient)
	if err != nil {
		return fmt.Errorf("committed offer: %w", err)
	}
	if unpublished {
		_, err := takeUnpublished(ctx, defaultOn, st)
		return err
	}
	if !defaultOn {
		return nil
	}
	o, err := offer.Default()
	if err != nil {
		return fmt.Errorf("default offer: %w", err)
	}
	offerCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := st.EnsureDefaultOffer(offerCtx, o, defaultOfferActor)
	if errors.Is(err, store.ErrOfferImportPending) {
		slog.Warn("default offer: left out while the committed offer is not imported; the engine serves without packages until the watch imports it", "detail", res.Detail)
		return nil
	}
	if err != nil {
		return err
	}
	slog.Info("default offer", "state", res.State, "wrote", res.Wrote, "detail", res.Detail)
	return nil
}

// defaultOfferActor is the audit actor of the default offer's one write.
const defaultOfferActor = "system:default-offer"

// takeUnpublished settles an engine whose cluster holds version 0 of the
// committed offer: no engine has published here, catalyst-api commits version
// 1 only after this engine published it, so waiting would never end. With
// defaultOn the default offer is written once (store.TakeDefaultOffer);
// without it only a recorded wait is released and the plans book stays the
// sovereign-admin's. It is called at start and at every observation of
// version 0 and repeats safely. An import of a published version that has
// started keeps waiting for that version.
func takeUnpublished(ctx context.Context, defaultOn bool, st *store.Store) (store.DefaultOfferResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if !defaultOn {
		state, detail, err := st.DefaultOfferOutcome(ctx)
		if err != nil {
			return store.DefaultOfferResult{}, err
		}
		// A default write that has started (no detail) is finished also with
		// the default offer off: half an offer is never published.
		if state != store.DefaultOfferStarted || detail != "" {
			return store.DefaultOfferResult{}, st.ReleaseUnpublishedWait(ctx)
		}
	}
	o, err := offer.Default()
	if err != nil {
		return store.DefaultOfferResult{}, fmt.Errorf("default offer: %w", err)
	}
	res, err := st.TakeDefaultOffer(ctx, o, defaultOfferActor)
	if errors.Is(err, store.ErrOfferImportPending) {
		return res, notImported(ctx, st, "the cluster holds version 0")
	}
	if err != nil {
		return res, err
	}
	if res.Wrote {
		slog.Info("default offer: the cluster holds version 0, no offer was published yet", "state", res.State, "detail", res.Detail)
	}
	return res, nil
}

// offerReadWithin and offerReadEvery bound the start's read of the committed
// offer: a read that keeps failing for offerReadWithin is recorded as not
// imported.
var offerReadWithin, offerReadEvery = time.Minute, 5 * time.Second

// adoptCommittedOffer imports the offer the cluster holds when the store
// wants it (no package settings and no decision, or an import pending). With
// the adapter off no committed offer exists by configuration: a wait an
// earlier start recorded is released and the default offer is taken as
// before. With the adapter on, an offer that is absent or that it cannot read
// or import is recorded as not imported with the reason (notImported) and the
// engine starts and waits for it. unpublished is true when the cluster holds
// version 0: nothing to import, nothing recorded, the caller settles the
// engine (takeUnpublished). The error is only the store's. newClient is
// called only when the store wants the offer and the adapter is on.
func adoptCommittedOffer(ctx context.Context, adapterOn bool, st *store.Store, newClient func() (kubernetes.Interface, error)) (unpublished bool, err error) {
	offerCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	wanted, err := st.OfferImportWanted(offerCtx)
	if err != nil {
		return false, err
	}
	if !wanted {
		return false, nil
	}
	if !adapterOn {
		return false, st.ReleaseOfferWait(offerCtx)
	}
	client, err := newClient()
	if err != nil {
		return false, notImported(ctx, st, "build the Kubernetes client: "+err.Error())
	}
	c, ok, err := openova.ReadCommittedOfferWithin(offerCtx, client, offerReadWithin, offerReadEvery)
	if err != nil {
		return false, notImported(ctx, st, err.Error())
	}
	if !ok {
		return false, notImported(ctx, st, "the cluster holds no committed offer")
	}
	if !c.Published() {
		return true, nil
	}
	res, err := offerpub.Import(offerCtx, st, c, "system:committed-offer")
	if err != nil {
		return false, notImported(ctx, st, "import: "+err.Error())
	}
	slog.Info("committed offer", "version", c.Version, "state", res.State, "wrote", res.Wrote, "detail", res.Detail)
	return false, nil
}

// notImported records why the committed offer was not imported
// (store.NoteOfferNotImported) and says so; it returns only the store's
// error, which stops the start.
func notImported(ctx context.Context, st *store.Store, reason string) error {
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	waits, err := st.NoteOfferNotImported(noteCtx, reason)
	if err != nil {
		return fmt.Errorf("record that the committed offer was not imported (%s): %w", reason, err)
	}
	if waits {
		slog.Warn("committed offer: not imported; the engine serves without packages until the watch imports it", "reason", reason)
		return nil
	}
	slog.Info("committed offer: none imported", "reason", reason)
	return nil
}

// importWhenWanted is the committed-offer watch's import: while the store
// wants the committed offer (an import pending), the offer the cluster now
// holds is imported; one that fails is recorded as not imported, and the
// next observation tries again. An engine whose offer is settled only reads
// its decision. Version 0 says that nobody has published: the engine takes
// its default offer (takeUnpublished) and publishes it through p, nil while
// the bus is off. Every observation of version 0 repeats both, so a write or
// a publication that failed is finished by the next one; an offer that is
// taken and published already is left as it is.
func importWhenWanted(st *store.Store, defaultOn bool, p api.OfferPublisher) func(context.Context, offerpub.Committed) {
	return func(ctx context.Context, c offerpub.Committed) {
		if !c.Published() {
			if _, err := takeUnpublished(ctx, defaultOn, st); err != nil {
				slog.Warn("default offer: not taken; the next observation of version 0 tries again", "error", err)
				return
			}
			if p == nil {
				return
			}
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second) // as a write's (api.publishOffer)
			defer cancel()
			if _, err := p.PublishIfChanged(pctx); err != nil {
				slog.Warn("offer: publication failed; the next write, tick or observation publishes it", "error", err)
			}
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		wanted, err := st.OfferImportWanted(ctx)
		if err != nil {
			slog.Warn("committed offer: reading whether it is wanted failed; the watch continues", "error", err)
			return
		}
		if !wanted {
			return
		}
		res, err := offerpub.Import(ctx, st, c, "system:committed-offer")
		if err != nil {
			if err := notImported(ctx, st, "import: "+err.Error()); err != nil {
				slog.Warn("committed offer: the watch continues", "error", err)
			}
			return
		}
		slog.Info("committed offer: imported by the watch", "version", c.Version, "state", res.State, "wrote", res.Wrote, "detail", res.Detail)
	}
}

// runOffer publishes the offer now and then at every nextOfferTick until ctx
// ends. The tick is a safety net: it publishes a price whose effective date
// has come and a write whose publication failed.
func runOffer(ctx context.Context, p api.OfferPublisher, now func() time.Time) {
	for {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second) // as a write's (api.publishOffer)
		_, err := p.PublishIfChanged(pctx)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("offer: publication failed; the next write or tick publishes it", "error", err)
		}
		t := time.NewTimer(nextOfferTick(now()).Sub(now()))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// nextOfferTick is the first 00:05 UTC after t.
func nextOfferTick(t time.Time) time.Time {
	t = t.UTC()
	next := time.Date(t.Year(), t.Month(), t.Day(), 0, 5, 0, 0, time.UTC)
	if !next.After(t) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}
