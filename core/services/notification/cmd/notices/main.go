// Command notices is the notification service of a Sovereign (ADR-0044): it
// takes a notice over HTTP, keeps it in its own database and hands it to a
// channel, either this Sovereign's mail server or the parent's service.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/channel/mail"
	"github.com/openova-io/openova/core/services/notification/internal/channel/parent"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/dispatch"
	"github.com/openova-io/openova/core/services/notification/internal/intake"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/report"
	"github.com/openova-io/openova/core/services/notification/internal/senderdomain"
	"github.com/openova-io/openova/core/services/notification/internal/store"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/health"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

const (
	readyTimeout    = 2 * time.Second
	probeTimeout    = 10 * time.Second
	probeFirst      = time.Second
	probeMax        = time.Minute
	shutdownTimeout = 15 * time.Second
	attemptTimeout  = 10 * time.Second // longer than the 8 s the parent may wait
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("notices stopped", "error", err)
		os.Exit(1)
	}
}

// openValkey returns the limiter's store. It connects at the first question, so
// that a Valkey that is away never keeps the service from starting.
func openValkey(c valkeyConfig) *quota.Valkey {
	return quota.NewValkey(func() (valkey.Client, error) {
		if c.PasswordFile == "" {
			return db.ConnectValkey(c.Addr)
		}
		password, err := os.ReadFile(filepath.Clean(c.PasswordFile))
		if err != nil {
			return nil, errors.New("the login of Valkey cannot be read")
		}
		return db.ConnectValkeyWithAuth(c.Addr, c.Username, strings.TrimSpace(string(password)))
	})
}

func run(ctx context.Context, getenv func(string) string) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	reviewer, err := tokenreview.NewInClusterTokenReviewer(cfg.Audience)
	if err != nil {
		return fmt.Errorf("token review: %w", err)
	}
	keys := credential.NewFiles(cfg.KeyDir)
	if err := keys.Check(); err != nil {
		return fmt.Errorf("keys: %w", err)
	}
	limiter := openValkey(cfg.Valkey)
	defer limiter.Close()
	database, err := openDatabase(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	if err := migrations.Up(ctx, database); err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	signals, err := store.Listen(cfg.Database.address)
	if err != nil {
		return errors.New("the database does not take a listener")
	}
	defer func() { _ = signals.Close() }()
	outgoing := &broker{url: cfg.NATSURL}
	defer outgoing.Close()

	system := clock.System{}
	registry := caller.NewPostgres(database, system)
	texts, err := catalogue.New()
	if err != nil {
		return fmt.Errorf("catalogue: %w", err)
	}
	domains := senderdomain.New(database, product.NewPostgres(database, system), keys, senderdomain.SystemDNS(), system, cfg.Reserved)
	limits, channels := quota.New(limiter, cfg.Limits, system), newChannels(cfg, texts, domains, system)
	s := newService(database, parts{
		Callers:   caller.NewTokens(cfg.Caller, reviewer, registry, system),
		Registry:  registry,
		Quota:     limits,
		Catalogue: texts,
		Vault:     keys,
		Channels:  channels,
		Domains:   domains,
		Events:    outgoing,
		Signals:   signals,
		Clock:     system,
		Source:    cfg.EventSource,
		Bounces:   cfg.Mail.BounceDomain,
	})
	gone := newLeaving(database, system, cfg.EventSource, limits, channels)
	s.follow = func(ctx context.Context) { gone.follow(ctx, outgoing) }
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if cfg.ReportAddr != "" {
		if s.reportsFrom, err = net.Listen("tcp", cfg.ReportAddr); err != nil {
			return errors.Join(fmt.Errorf("listen for delivery reports: %w", err), listener.Close())
		}
	}
	slog.Info("notices started", "mode", cfg.Mode, "address", cfg.ListenAddr, "offerOutside", cfg.Caller.OfferOutside)
	sayWhatBouncesLose(slog.Default(), cfg)
	return s.serve(ctx, listener)
}

// sayWhatBouncesLose says once, at the start, what the operator gives up where
// the mail server takes only the login's own address as envelope sender.
func sayWhatBouncesLose(log *slog.Logger, cfg config) {
	if cfg.Mail.Host == "" || cfg.ReportAddr != "" {
		return
	}
	if cfg.Mail.BounceDomain != "" {
		log.Warn("no address for delivery reports is set: a mail that bounces later stays sent",
			"setting", "NOTIFICATION_REPORT_ADDR")
		return
	}
	log.Warn("no bounce domain is set: every mail leaves with the sender's own address as envelope sender; "+
		"a mail that bounces later goes to that mailbox, is not attributed to its notice, and the notice stays sent",
		"setting", "NOTIFICATION_MAIL_BOUNCE_DOMAIN")
}

// newChannels returns the one way out of this Sovereign's mode, or none where
// the Sovereign has no mail server to send through.
func newChannels(cfg config, texts channel.Renderer, senders mail.Senders, c clock.Clock) []channel.Channel {
	if cfg.Mode == modeParent {
		client := &http.Client{
			Timeout: attemptTimeout,
			// The request carries a token and a sign-in code: it goes to the
			// configured address or nowhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return []channel.Channel{parent.New(cfg.Parent, client, c)}
	}
	if cfg.Mail.Host == "" {
		return nil
	}
	return []channel.Channel{mail.New(cfg.Mail, texts, senders, c)}
}

// parts are the ports the service is put together from.
type parts struct {
	Callers   caller.Authenticator
	Registry  caller.Registry
	Quota     quota.Limiter
	Catalogue catalogue.Catalogue
	Vault     credential.Vault
	Channels  []channel.Channel
	Domains   *senderdomain.Registry
	Events    dispatch.Publisher
	Signals   store.Signals
	Clock     clock.Clock
	Source    string
	Bounces   string // the domain the delivery reports come back to
}

type service struct {
	handler    http.Handler
	dispatcher *dispatch.Dispatcher
	path       *path
	domains    *senderdomain.Registry
	follow     func(context.Context) // consumes events until its context ends; nil: none
	reports    *report.Receiver
	// reportsFrom is the mail server's way in; nil: no report arrives.
	reportsFrom net.Listener
}

func newService(database *sql.DB, p parts) *service {
	notices := store.NewPostgres(database, p.Clock).WithSource(p.Source)
	s := &service{
		path: newPath(p.Channels), domains: p.Domains,
		reports: report.New(p.Bounces, notices, slog.Default()),
		dispatcher: dispatch.New(dispatch.Deps{
			Store: notices, Signals: p.Signals, Channels: p.Channels, Catalogue: p.Catalogue,
			Vault: p.Vault, Events: p.Events, Clock: p.Clock,
		}, dispatch.Settings{Attempt: attemptTimeout}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", health.Handler())
	mux.Handle("GET /readyz", ready(database, s.path))
	intake.Routes(mux, intake.Deps{
		Callers: p.Callers, Quota: p.Quota, Catalogue: p.Catalogue, Channels: p.Channels,
		Products: product.NewPostgres(database, p.Clock), SenderDomains: p.Domains,
		Vault: p.Vault, Store: notices, Signals: p.Signals, Clock: p.Clock,
		Follow: follower(p.Channels, notices),
	})
	caller.Routes(mux, p.Callers, p.Registry)
	s.handler = middleware.Chain(mux, middleware.Recovery, middleware.RequestID, middleware.Logger)
	return s
}

// follower asks the parent for the later state, where a parent sends.
func follower(channels []channel.Channel, notices report.Sent) intake.Follower {
	for _, c := range channels {
		if p, ok := c.(report.Parent); ok {
			return report.NewFollower(p, notices, slog.Default())
		}
	}
	return nil
}

// serve answers and dispatches until ctx ends. The requests in flight finish
// first and the dispatcher after them, so that a caller who waits for a state
// still gets it.
func (s *service) serve(ctx context.Context, l net.Listener) error {
	working, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	server := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      intake.MaxWait + 10*time.Second,
		IdleTimeout:       time.Minute,
	}
	var work sync.WaitGroup
	failed := make(chan error, 3)
	work.Add(3)
	go func() {
		defer work.Done()
		if err := s.dispatcher.Run(working); err != nil && working.Err() == nil {
			failed <- fmt.Errorf("dispatcher: %w", err)
		}
	}()
	go func() {
		defer work.Done()
		s.path.watch(working)
	}()
	if s.follow != nil {
		work.Add(1)
		go func() {
			defer work.Done()
			s.follow(working)
		}()
	}
	if s.reportsFrom != nil {
		work.Add(1)
		go func() {
			defer work.Done()
			if err := s.reports.Serve(working, s.reportsFrom); err != nil {
				failed <- fmt.Errorf("delivery reports: %w", err)
			}
		}()
	}
	go func() {
		defer work.Done()
		s.domains.Run(working)
	}()
	go func() {
		if err := server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("server: %w", err)
		}
	}()

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	closing, done := context.WithTimeout(working, shutdownTimeout)
	defer done()
	err = errors.Join(err, server.Shutdown(closing))
	stop()
	work.Wait()
	return err
}

// ready answers from the own database alone. A parent that is down must not
// take this Sovereign's replicas out of service, so the path is only shown.
func ready(database *sql.DB, p *path) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		answer := struct {
			Status string `json:"status"`
			Path   string `json:"path,omitempty"`
		}{"ready", p.state()}
		status := http.StatusOK
		if err := database.PingContext(ctx); err != nil {
			answer.Status, status = "database-unavailable", http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(answer)
	})
}

// prober is the check of the way to the parent, without a notice.
type prober interface {
	Probe(ctx context.Context) error
}

// path is what the last probe of the parent said.
type path struct {
	shown bool // only a channel to a parent has a path
	probe prober
	open  atomic.Bool
	first time.Duration
}

func newPath(channels []channel.Channel) *path {
	p := &path{first: probeFirst}
	for _, c := range channels {
		if c.Name() == catalogue.Parent {
			p.shown = true
			p.probe, _ = c.(prober)
		}
	}
	return p
}

func (p *path) state() string {
	switch {
	case !p.shown:
		return ""
	case p.open.Load():
		return "open"
	}
	return "closed"
}

// watch probes at the start, and again with a growing pause only while the path
// is closed.
func (p *path) watch(ctx context.Context) {
	if p.probe == nil {
		return
	}
	repeat(ctx, p.first, "the path to the parent is closed", func() error {
		attempt, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		if err := p.probe.Probe(attempt); err != nil {
			return err
		}
		p.open.Store(true)
		slog.Info("the path to the parent is open")
		return nil
	})
}

// repeat runs do until it succeeds or ctx ends, with a growing pause after each
// failure, which it logs as failed.
func repeat(ctx context.Context, first time.Duration, failed string, do func() error) {
	for pause := first; ; pause = min(2*pause, probeMax) {
		err := do()
		if err == nil || ctx.Err() != nil {
			return
		}
		slog.Warn(failed, "error", err, "again", pause.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// broker connects at the first event. A broker that is down never stops a
// notice: its events wait in the outbox.
type broker struct {
	url  string
	mu   sync.Mutex
	conn *events.NATSConn
}

var _ dispatch.Publisher = (*broker)(nil)

func (b *broker) PublishRaw(ctx context.Context, subject, msgID string, body []byte) error {
	conn, err := b.connected(ctx)
	if err != nil {
		return err
	}
	return conn.PublishRaw(ctx, subject, msgID, body)
}

func (b *broker) connected(ctx context.Context) (*events.NATSConn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		return b.conn, nil
	}
	conn, err := events.ConnectNATS(b.url)
	if err != nil {
		return nil, err
	}
	if err := conn.EnsureCatalystOrgStream(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	b.conn = conn
	return conn, nil
}

func (b *broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
}
