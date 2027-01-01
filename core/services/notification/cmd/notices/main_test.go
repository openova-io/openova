package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	netmail "net/mail"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/channel/mail"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const (
	code   = "918273"
	secret = "not-a-real-password"
)

func env(change map[string]string) func(string) string {
	all := map[string]string{
		"NOTIFICATION_MODE": "own", "NOTIFICATION_DATABASE_URL": "postgres://u:" + secret + "@db.example.org/n",
		"NOTIFICATION_KEYS_DIR": "/keys", "NOTIFICATION_NATS_URL": "nats://nats.example.org:4222", "NOTIFICATION_VALKEY_ADDR": "valkey.example.org:6379",
		"NOTIFICATION_MAIL_HOST": "mail.example.org", "NOTIFICATION_MAIL_FROM": "no-reply@example.org", "NOTIFICATION_MAIL_BOUNCE_DOMAIN": "example.org",
		"NOTIFICATION_MAIL_USER_FILE": "/smtp/user", "NOTIFICATION_MAIL_PASSWORD_FILE": "/smtp/password",
	}
	for k, v := range change {
		all[k] = v
	}
	return func(name string) string { return all[name] }
}

func TestConfigOwn(t *testing.T) {
	c, err := loadConfig(env(map[string]string{
		"NOTIFICATION_OFFER_OUTSIDE": "true", "NOTIFICATION_PUBLIC_URL": "https://notification.example.org/",
		"NOTIFICATION_RESERVED_DOMAINS": "cloud.example.net,homes.example.com", "NOTIFICATION_MAIL_FROM": "no-reply@notify.example.org",
		"NOTIFICATION_ADMIN_SUBJECTS": "system:serviceaccount:a:b, system:serviceaccount:c:d", "NOTIFICATION_QUOTA_CREDENTIALS": "7, 3s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8080" || c.Audience != "notification" || c.Mail.Port != "587" || c.Mail.Host != "mail.example.org" {
		t.Errorf("defaults or mail settings are wrong: address %s audience %s mail %s:%s", c.ListenAddr, c.Audience, c.Mail.Host, c.Mail.Port)
	}
	if strings.Join(c.Reserved, " ") != "cloud.example.net homes.example.com notify.example.org example.org" {
		t.Errorf("reserved domains: %v", c.Reserved)
	}
	// The address for returned mail has the sender's domain: it counts once.
	if same, err := loadConfig(env(nil)); err != nil || strings.Join(same.Reserved, " ") != "example.org" {
		t.Errorf("reserved domains: %v, %v", same.Reserved, err)
	}
	if !c.Caller.OfferOutside || c.Caller.PublicURL != "https://notification.example.org" || len(c.Caller.AdminSubjects) != 2 {
		t.Errorf("caller settings: %+v", c.Caller)
	}
	if c.Limits.Credentials != (quota.Rate{Burst: 7, Every: 3 * time.Second}) || c.Limits.Notices.Burst == 0 {
		t.Errorf("limits: %+v", c.Limits)
	}
}

func TestConfigParentServesNoChild(t *testing.T) {
	c, err := loadConfig(env(map[string]string{
		"NOTIFICATION_MODE": "parent", "NOTIFICATION_PARENT_URL": "https://notification.example.org",
		"NOTIFICATION_PARENT_TOKEN_FILE": "/token", "NOTIFICATION_OFFER_OUTSIDE": "true", "NOTIFICATION_MAIL_HOST": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Caller.OfferOutside {
		t.Error("a Sovereign that sends through a parent offers the service to children")
	}
	if c.Parent.BaseURL != "https://notification.example.org" || c.Parent.TokenFile != "/token" {
		t.Errorf("parent settings: %+v", c.Parent)
	}
}

func TestConfigRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change map[string]string
		says   string
	}{
		"no mode":                  {map[string]string{"NOTIFICATION_MODE": ""}, "NOTIFICATION_MODE"},
		"unknown mode":             {map[string]string{"NOTIFICATION_MODE": "relay"}, "NOTIFICATION_MODE"},
		"no database":              {map[string]string{"NOTIFICATION_DATABASE_URL": ""}, "NOTIFICATION_DATABASE_URL"},
		"mail without a sender":    {map[string]string{"NOTIFICATION_MAIL_FROM": ""}, "NOTIFICATION_MAIL_FROM"},
		"a sender without address": {map[string]string{"NOTIFICATION_MAIL_FROM": secret}, "NOTIFICATION_MAIL_FROM must be an address or"},
		"a sender in brackets":     {map[string]string{"NOTIFICATION_MAIL_FROM": "<" + secret + "@example.org>"}, "NOTIFICATION_MAIL_FROM must be an address or"},
		"parent without https":     {map[string]string{"NOTIFICATION_MODE": "parent", "NOTIFICATION_PARENT_TOKEN_FILE": "/t", "NOTIFICATION_PARENT_URL": "http://u:" + secret + "@example.org"}, "NOTIFICATION_PARENT_URL"},
		"offer without url":        {map[string]string{"NOTIFICATION_OFFER_OUTSIDE": "true"}, "NOTIFICATION_PUBLIC_URL"},
		"offer unreadable":         {map[string]string{"NOTIFICATION_OFFER_OUTSIDE": "maybe"}, "NOTIFICATION_OFFER_OUTSIDE"},
		"rate without time":        {map[string]string{"NOTIFICATION_QUOTA_RECIPIENT": "5"}, "NOTIFICATION_QUOTA_RECIPIENT"},
		"rate of nothing":          {map[string]string{"NOTIFICATION_QUOTA_LOCAL": "0,1s"}, "NOTIFICATION_QUOTA_LOCAL"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(env(tc.change))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the error does not name %s: %v", tc.says, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Error("the error repeats a password")
			}
		})
	}
}

func TestConfigSender(t *testing.T) {
	for in, want := range map[string]netmail.Address{
		"no-reply@example.org":                 {Address: "no-reply@example.org"},
		"Example Cloud <no-reply@example.org>": {Name: "Example Cloud", Address: "no-reply@example.org"},
	} {
		c, err := loadConfig(env(map[string]string{"NOTIFICATION_MAIL_FROM": in}))
		if err != nil || c.Mail.From != want {
			t.Errorf("%q gives %+v, %v", in, c.Mail.From, err)
		}
	}
}

func TestStartSaysWhatBouncesLose(t *testing.T) {
	for name, tc := range map[string]struct {
		change map[string]string
		lines  int
		names  string
	}{
		"with a report address":    {map[string]string{"NOTIFICATION_REPORT_ADDR": ":2525"}, 0, ""},
		"without a report address": {nil, 1, "NOTIFICATION_REPORT_ADDR"},
		"without a bounce domain":  {map[string]string{"NOTIFICATION_MAIL_BOUNCE_DOMAIN": ""}, 1, "NOTIFICATION_MAIL_BOUNCE_DOMAIN"},
		"without a mail server":    {map[string]string{"NOTIFICATION_MAIL_BOUNCE_DOMAIN": "", "NOTIFICATION_MAIL_HOST": ""}, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := loadConfig(env(tc.change))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			sayWhatBouncesLose(slog.New(slog.NewJSONHandler(&out, nil)), c)
			if got := strings.Count(out.String(), "\n"); got != tc.lines {
				t.Fatalf("%d lines: %s", got, out.String())
			}
			if tc.lines == 0 {
				return
			}
			var line map[string]any
			if err := json.Unmarshal(out.Bytes(), &line); err != nil || line["setting"] != tc.names {
				t.Errorf("the line is %s (%v)", out.String(), err)
			}
			if strings.Contains(out.String(), "@") {
				t.Errorf("the line carries an address: %s", out.String())
			}
		})
	}
}

func TestReportAddress(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"NOTIFICATION_REPORT_ADDR": ":2525"}))
	if err != nil || c.ReportAddr != ":2525" {
		t.Errorf("the address is %q (%v)", c.ReportAddr, err)
	}
	_, err = loadConfig(env(map[string]string{"NOTIFICATION_REPORT_ADDR": ":2525", "NOTIFICATION_MAIL_BOUNCE_DOMAIN": ""}))
	if err == nil || !strings.Contains(err.Error(), "NOTIFICATION_REPORT_ADDR") {
		t.Errorf("without a bounce domain: %v", err)
	}
}

func TestConfigWithoutMail(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"NOTIFICATION_MAIL_HOST": "", "NOTIFICATION_MAIL_FROM": ""}))
	if err != nil {
		t.Fatal(err)
	}
	if got := newChannels(c, nil, nil, clock.System{}); len(got) != 0 {
		t.Errorf("without a mail server there are %d channels", len(got))
	}
}

func TestOneChannelPerMode(t *testing.T) {
	for mode, want := range map[string]string{modeOwn: "mail", modeParent: catalogue.Parent} {
		if got := newChannels(config{Mode: mode, Mail: mail.Config{Host: "mail.example.org"}}, nil, nil, clock.System{}); len(got) != 1 || got[0].Name() != want {
			t.Errorf("mode %s sends by %v, want %s", mode, got, want)
		}
	}
}

// outlet stands for the way to the parent.
type outlet struct {
	mu     sync.Mutex
	name   string
	closed int // probes that fail before one succeeds
	probes int
	sent   []channel.Message
}

func (o *outlet) Name() string                     { return o.name }
func (o *outlet) Carries(to notice.Recipient) bool { return to.Mail != "" }

func (o *outlet) Render(context.Context, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{}, nil
}

func (o *outlet) Send(_ context.Context, m channel.Message, _ channel.Rendered) (channel.Result, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sent = append(o.sent, m)
	return channel.Result{State: notice.Sent}, nil
}

func (o *outlet) Probe(context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.probes++
	if o.probes <= o.closed {
		return errors.New("no answer")
	}
	return nil
}

func (o *outlet) count() (probes, sent int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.probes, len(o.sent)
}

func TestPathIsProbedOnlyWhileClosed(t *testing.T) {
	o := &outlet{name: catalogue.Parent, closed: 2}
	p := newPath([]channel.Channel{o})
	p.first = time.Millisecond
	if p.state() != "closed" {
		t.Errorf("before the first probe the path is %q", p.state())
	}
	p.watch(context.Background())
	if probes, _ := o.count(); probes != 3 || p.state() != "open" {
		t.Errorf("%d probes, path %q", probes, p.state())
	}
	if own := newPath([]channel.Channel{&outlet{name: "mail"}}); own.state() != "" {
		t.Errorf("the mode own shows a path %q", own.state())
	}
}

type testCallers struct{}

func (testCallers) Authenticate(_ context.Context, bearer string) (caller.Caller, error) {
	switch bearer {
	case "console":
	case "shop", "stall":
		return caller.Caller{ID: "organization/acme/" + bearer, Kind: caller.Organization, Account: "uid-" + bearer, DisplayName: bearer}, nil
	case "later shop": // of a later Organization with the same name
		return caller.Caller{ID: "organization/acme/shop", Kind: caller.Organization, Account: "uid-later", DisplayName: "shop"}, nil
	default:
		return caller.Caller{}, caller.ErrUnauthenticated
	}
	return caller.Caller{ID: "console", Kind: caller.Service, DisplayName: "Example"}, nil
}

type openQuota struct{}

func (openQuota) Take(context.Context, quota.Ask) (quota.Decision, error) {
	return quota.Decision{Allowed: true}, nil
}

func (openQuota) Use(context.Context, string, string, bool) (quota.Use, error) {
	return quota.Use{Rate: quota.Rate{Burst: 1, Every: time.Second}, Remaining: 1}, nil
}

type testVault struct{}

func turn(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = b ^ 0xff
	}
	return out
}

func (testVault) Seal(_ string, plain []byte) (credential.Sealed, error) {
	return credential.Sealed{KeyID: "k1", Data: turn(plain)}, nil
}
func (testVault) Open(_ string, s credential.Sealed) ([]byte, error) { return turn(s.Data), nil }
func (testVault) RequestMAC(id string, canonical []byte) (credential.MAC, error) {
	sum := sha256.Sum256(append([]byte(id+"|"), canonical...))
	return credential.MAC{KeyID: "k1", Sum: sum[:]}, nil
}
func (v testVault) SameRequest(id string, canonical []byte, m credential.MAC) (bool, error) {
	own, err := v.RequestMAC(id, canonical)
	return bytes.Equal(own.Sum, m.Sum), err
}
func (testVault) RecipientHash(to notice.Recipient) ([]byte, error) {
	sum := sha256.Sum256([]byte(to.Mail))
	return sum[:], nil
}

type testEvents struct{}

func (testEvents) PublishRaw(context.Context, string, string, []byte) error { return nil }

// logged is a log that two goroutines may write.
type logged struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logged) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func testDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("notices_%d", time.Now().UnixNano())
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	database, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := database.Exec(`CREATE SCHEMA ` + name); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = database.Exec(`DROP SCHEMA ` + name + ` CASCADE`)
		_ = database.Close()
	})
	if err := migrations.Up(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	return database, u.String()
}

func call(t *testing.T, method, target, bearer, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Prefer", "wait=8")
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(out)
}

// The whole command but its adapters: a notice comes in over HTTP, goes out by
// the channel, and the caller who waits hears that it was sent.
func TestNoticeGoesThroughTheService(t *testing.T) {
	database, dsn := testDatabase(t)
	log := &logged{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	signals, err := store.Listen(func() (string, error) { return dsn, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signals.Close() }()
	texts, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	out := &outlet{name: catalogue.Parent}
	s := newService(database, parts{
		Callers: testCallers{}, Registry: caller.NewPostgres(database, clock.System{}), Quota: openQuota{},
		Domains:   testDomains(database, noDNS{}),
		Catalogue: texts, Vault: testVault{}, Channels: []channel.Channel{out}, Events: testEvents{}, Signals: signals, Clock: clock.System{},
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + l.Addr().String()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- s.serve(ctx, l) }()

	key, err := store.NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"notice": "sign-in-code", "to": map[string]any{"mail": "owner@example.org"}, "language": "en",
		"values":    map[string]any{"code": code, "validMinutes": 10},
		"expiresAt": time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	status, answer := call(t, http.MethodPost, base+"/v1/notices", "console", key, string(body))
	if status/100 != 2 || !strings.Contains(answer, `"sent"`) {
		t.Errorf("status %d, answer says sent: %t", status, strings.Contains(answer, `"sent"`))
	}
	if again, _ := call(t, http.MethodPost, base+"/v1/notices", "console", key, string(body)); again/100 != 2 {
		t.Errorf("the repeat answers %d", again)
	}
	if _, sent := out.count(); sent != 1 {
		t.Errorf("sent %d times", sent)
	}
	if status, _ := call(t, http.MethodPost, base+"/v1/notices", "stranger", key, string(body)); status != http.StatusUnauthorized {
		t.Errorf("a stranger gets %d", status)
	}
	if status, _ := call(t, http.MethodGet, base+"/v1/deliveries", "console", "", ""); status != http.StatusNotFound {
		t.Errorf("a route that is not built answers %d", status)
	}
	if status, _ := call(t, http.MethodGet, base+"/healthz", "", "", ""); status != http.StatusOK {
		t.Errorf("healthz %d", status)
	}
	if status, answer := call(t, http.MethodGet, base+"/readyz", "", "", ""); status != http.StatusOK || !strings.Contains(answer, `"path":"open"`) {
		t.Errorf("readyz %d %s", status, answer)
	}

	stop()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("stop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the service does not stop")
	}
	if strings.Contains(log.String(), code) || strings.Contains(log.String(), "owner@example.org") {
		t.Error("the log repeats a code or a recipient")
	}
}

func TestReadyDependsOnTheDatabaseOnly(t *testing.T) {
	database, _ := testDatabase(t)
	handler := ready(database, newPath([]channel.Channel{&outlet{name: catalogue.Parent, closed: 1 << 30}}))
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(l) }()
	defer func() { _ = server.Close() }()
	target := "http://" + l.Addr().String() + "/readyz"
	if status, answer := call(t, http.MethodGet, target, "", "", ""); status != http.StatusOK || !strings.Contains(answer, `"path":"closed"`) {
		t.Errorf("with a closed path: %d %s", status, answer)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if status, _ := call(t, http.MethodGet, target, "", "", ""); status != http.StatusServiceUnavailable {
		t.Errorf("without a database: %d", status)
	}
}

// Closing the database in the test above keeps its schema on a throwaway
// server; a broker that is away answers with an error and stops nothing.
func TestBrokerAwayIsAnError(t *testing.T) {
	b := &broker{url: "nats://127.0.0.1:1"}
	defer b.Close()
	if err := b.PublishRaw(context.Background(), "catalyst.notification.accepted.v1", "1", nil); err == nil {
		t.Error("published without a broker")
	}
}
