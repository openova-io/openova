package natstest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// These tests run the server of the chart with the accounts that the chart
// renders (SEC-664), and judge it by the register of event subjects: what an
// account may do is read from the contract here, never from the rendered rights.

// busPlatform is the chart's render; its test platform-render-unchanged holds it.
const busPlatform = "platform/nats-jetstream/chart/tests/testdata/platform.yaml"

type busSubject struct {
	Subject              string
	Producers, Consumers []string
}

type busReader struct {
	Group, Durable     string
	Ordered, Core      bool
	Subjects, Patterns []string
}

type busAccount struct {
	Name, Component string
	Publishes       *bool
	Reads           []busReader
}

type busContract struct {
	Subjects         []busSubject
	Accounts         []busAccount
	PlatformAccounts []busAccount `yaml:"platformAccounts"`
}

func readContract(t *testing.T) busContract {
	t.Helper()
	var c busContract
	for _, f := range []string{"docs/contracts/C3-event-subjects.yaml", "docs/contracts/C3-bus-accounts.yaml"} {
		raw, err := readFromRoot(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if len(c.Subjects) == 0 || len(c.Accounts) == 0 || len(c.PlatformAccounts) == 0 {
		t.Fatal("the contract has no subject or no account")
	}
	return c
}

// subjectsOf resolves a reader without a list: the subjects of its component
// that no reader of the component names.
func (c busContract) subjectsOf(a busAccount, r busReader) []string {
	if len(r.Subjects) > 0 {
		return r.Subjects
	}
	var named, out []string
	for _, o := range c.Accounts {
		for _, or := range o.Reads {
			if o.Component == a.Component {
				named = append(named, or.Subjects...)
			}
		}
	}
	for _, s := range c.Subjects {
		if slices.Contains(s.Consumers, a.Component) && !slices.Contains(named, s.Subject) {
			out = append(out, s.Subject)
		}
	}
	return out
}

// bus is one server with the rendered accounts and the stream of the platform.
type bus struct {
	*Server
	contract busContract
}

func password(account string) string { return "pw-" + account + "-e1" }

func busVariable(account string) string {
	return "BUS_PASSWORD_" + strings.ToUpper(strings.ReplaceAll(account, "-", "_"))
}

// renderedAccounts is the accounts.conf of the chart's render.
func renderedAccounts(t *testing.T) string {
	t.Helper()
	raw, err := readFromRoot(busPlatform)
	if err != nil {
		t.Fatal(err)
	}
	for d := yaml.NewDecoder(bytes.NewReader(raw)); ; {
		var o struct {
			Kind     string
			Metadata struct{ Name string }
			Data     map[string]string
		}
		if err := d.Decode(&o); errors.Is(err, io.EOF) {
			t.Fatalf("%s holds no ConfigMap nats-jetstream-accounts with accounts.conf", busPlatform)
		} else if err != nil {
			t.Fatal(err)
		}
		if o.Kind == "ConfigMap" && o.Metadata.Name == "nats-jetstream-accounts" && o.Data["accounts.conf"] != "" {
			return o.Data["accounts.conf"]
		}
	}
}

func startBus(t *testing.T, accounts string) *bus {
	t.Helper()
	b := &bus{contract: readContract(t)}
	dir := t.TempDir()
	conf := filepath.Join(dir, "accounts.conf")
	if err := os.WriteFile(conf, []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, a := range slices.Concat(b.contract.Accounts, b.contract.PlatformAccounts) {
		env = append(env, fmt.Sprintf("%s=%q", busVariable(a.Name), password(a.Name)))
	}
	b.Server = StartConfig(t, filepath.Join(dir, "store"), conf, env...)

	stream := CatalystOrg
	stream.Storage = jetstream.MemoryStorage
	if _, err := b.js(t, streamController).CreateStream(t.Context(), stream); err != nil {
		t.Fatalf("the account stream-controller makes the stream: %v", err)
	}
	return b
}

// streamController is the account of the JetStream controller, whose program is
// not ours: it connects with a user and a password and has no setting for the
// prefix of its inbox (createNatsConn in internal/controller/client.go of nack).
const streamController = "stream-controller"

// dial connects as the program of the account does.
func (b *bus) dial(account, password string) (*nats.Conn, error) {
	opts := []nats.Option{nats.UserInfo(account, password), nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {})}
	if account == streamController {
		opts = append(opts, nats.MaxReconnects(-1))
	} else {
		opts = append(opts, nats.CustomInboxPrefix("_INBOX_"+account))
	}
	return nats.Connect(b.URL, opts...)
}

func (b *bus) as(t *testing.T, account string) *nats.Conn {
	t.Helper()
	nc, err := b.dial(account, password(account))
	if err != nil {
		t.Fatalf("the account %s signs in: %v", account, err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func (b *bus) js(t *testing.T, account string) jetstream.JetStream {
	t.Helper()
	js, err := jetstream.New(b.as(t, account))
	if err != nil {
		t.Fatal(err)
	}
	return js
}

// refusal says whether the server refused the last act of the connection on the
// subject, by the text of its answer. Flush waits for that answer.
func refusal(t *testing.T, nc *nats.Conn, act, subject string) bool {
	t.Helper()
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	err := nc.LastError()
	return err != nil && strings.Contains(strings.ToLower(err.Error()), fmt.Sprintf("permissions violation for %s to %q", act, strings.ToLower(subject)))
}

func refusesPublish(t *testing.T, nc *nats.Conn, subject string, body []byte) bool {
	t.Helper()
	if err := nc.Publish(subject, body); err != nil {
		t.Fatal(err)
	}
	return refusal(t, nc, "publish", subject)
}

func refusesSubscribe(t *testing.T, nc *nats.Conn, subject string) bool {
	t.Helper()
	sub, err := nc.SubscribeSync(subject)
	if err != nil {
		t.Fatal(err)
	}
	refused := refusal(t, nc, "subscription", subject)
	_ = sub.Unsubscribe()
	return refused
}

// stored is the number of messages of the stream on the subject.
func (b *bus) stored(t *testing.T, subject string) uint64 {
	t.Helper()
	nc := b.as(t, "stream-controller")
	reply, err := nc.Request("$JS.API.STREAM.INFO.CATALYST_ORG", []byte(`{"subjects_filter":">"}`), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		State struct {
			Subjects map[string]uint64 `json:"subjects"`
		} `json:"state"`
	}
	if err := json.Unmarshal(reply.Data, &info); err != nil {
		t.Fatal(err)
	}
	return info.State.Subjects[subject]
}

func TestEachAccountPublishesTheSubjectsOfItsServiceAndNoOther(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	published := map[string]bool{}
	for _, a := range slices.Concat(b.contract.Accounts, b.contract.PlatformAccounts) {
		nc := b.as(t, a.Name)
		for _, s := range b.contract.Subjects {
			owns := a.Component != "" && slices.Contains(s.Producers, a.Component) && (a.Publishes == nil || *a.Publishes)
			if owns {
				published[s.Subject] = true
				js, err := jetstream.New(nc)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := js.Publish(t.Context(), s.Subject, []byte(a.Name)); err != nil {
					t.Errorf("%s publishes its own subject %s: %v", a.Name, s.Subject, err)
				}
				continue
			}
			before := b.stored(t, s.Subject)
			if !refusesPublish(t, nc, s.Subject, []byte("x")) {
				t.Errorf("%s publishes %s, which belongs to %v, and the bus does not refuse it", a.Name, s.Subject, s.Producers)
			}
			if after := b.stored(t, s.Subject); after != before {
				t.Errorf("the refused event of %s on %s is in the stream", a.Name, s.Subject)
			}
		}
		for _, other := range []string{"catalyst.not.registered.v1", "$SYS.REQ.SERVER.PING", "_INBOX_billing.x", "function-test.x"} {
			if a.Name != "billing" && !refusesPublish(t, nc, other, nil) {
				t.Errorf("%s publishes %s and the bus does not refuse it", a.Name, other)
			}
		}
	}
	for _, s := range b.contract.Subjects {
		if len(s.Producers) > 0 && !published[s.Subject] {
			t.Errorf("no account publishes %s, whose register entry names %v", s.Subject, s.Producers)
		}
	}
}

func TestEachAccountReadsTheSubjectsOfItsServiceAndNoOther(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	// One event on every subject that has a publisher, by its own account.
	for _, a := range b.contract.Accounts {
		js := b.js(t, a.Name)
		for _, s := range b.contract.Subjects {
			if slices.Contains(s.Producers, a.Component) && (a.Publishes == nil || *a.Publishes) {
				if _, err := js.Publish(t.Context(), s.Subject, []byte(a.Name)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, a := range slices.Concat(b.contract.Accounts, b.contract.PlatformAccounts) {
		nc := b.as(t, a.Name)
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		reads, core, own := map[string]bool{}, []string{}, []string{}
		for _, r := range a.Reads {
			for _, s := range b.contract.subjectsOf(a, r) {
				if r.Core {
					core = append(core, s)
					continue
				}
				reads[s] = true
				cfg := jetstream.ConsumerConfig{FilterSubject: s, AckPolicy: jetstream.AckExplicitPolicy}
				switch {
				case r.Group != "":
					cfg.Durable = r.Group + "-" + strings.ReplaceAll(s, ".", "-")
				case r.Durable != "":
					cfg.Durable = r.Durable
				case r.Ordered:
					newestOf(t, js, a.Name, s, b.stored(t, s))
					readInOrder(t, js, a.Name, s, b.stored(t, s))
					continue
				}
				own = append(own, cfg.Durable)
				readOnce(t, js, a.Name, cfg, b.stored(t, s))
			}
			core = append(core, r.Patterns...)
		}
		for _, s := range b.contract.Subjects {
			if !slices.ContainsFunc(core, func(p string) bool { return takes(p, s.Subject) }) && !refusesSubscribe(t, nc, s.Subject) {
				t.Errorf("%s subscribes to %s and the bus does not refuse it", a.Name, s.Subject)
			}
			// The answer to this request would carry an event to any subject that the request names.
			if !refusesPublish(t, nc, "$JS.API.DIRECT.GET.CATALYST_ORG."+s.Subject, nil) {
				t.Errorf("%s gets the last event of %s and the bus does not refuse it", a.Name, s.Subject)
			}
			if reads[s.Subject] {
				continue
			}
			for _, name := range append([]string{"any"}, own...) {
				create := "$JS.API.CONSUMER.CREATE.CATALYST_ORG." + name + "." + s.Subject
				if !refusesPublish(t, nc, create, nil) {
					t.Errorf("%s makes the consumer %s on %s, which %v read, and the bus does not refuse it", a.Name, name, s.Subject, s.Consumers)
				}
			}
		}
		for _, p := range core {
			if refusesSubscribe(t, nc, p) {
				t.Errorf("%s does not get its own pattern %s", a.Name, p)
			}
		}
		for _, wide := range []string{">", "*", "catalyst.>", "catalyst.*.>", "catalyst.tenant.*", "_INBOX.>", "_INBOX_>", "_INBOX_nobody.>", "$JS.>", "$JS.EVENT.ADVISORY.>", "$SYS.>"} {
			if wide == "_INBOX.>" && a.Name == streamController {
				continue // its own, and no other account's
			}
			if !refusesSubscribe(t, nc, wide) {
				t.Errorf("%s subscribes to %s and the bus does not refuse it", a.Name, wide)
			}
		}
		for _, o := range b.contract.Accounts {
			if o.Name != a.Name && !refusesSubscribe(t, nc, "_INBOX_"+o.Name+".>") {
				t.Errorf("%s subscribes to the answers of %s and the bus does not refuse it", a.Name, o.Name)
			}
			if o.Name == a.Name {
				continue
			}
			for _, r := range o.Reads {
				for _, s := range b.contract.subjectsOf(o, r) {
					name := r.Durable
					if r.Group != "" {
						name = r.Group + "-" + strings.ReplaceAll(s, ".", "-")
					}
					if name == "" {
						continue
					}
					for _, api := range []string{"$JS.API.CONSUMER.MSG.NEXT.CATALYST_ORG." + name, "$JS.API.CONSUMER.DELETE.CATALYST_ORG." + name, "$JS.ACK.CATALYST_ORG." + name + ".1.1.1.1.0"} {
						if !refusesPublish(t, nc, api, nil) {
							t.Errorf("%s asks %s, the consumer of %s, and the bus does not refuse it", a.Name, api, o.Name)
						}
					}
				}
			}
		}
		for _, api := range []string{
			"STREAM.PURGE.CATALYST_ORG", "STREAM.DELETE.CATALYST_ORG", "STREAM.MSG.GET.CATALYST_ORG", "STREAM.MSG.DELETE.CATALYST_ORG",
			"STREAM.SNAPSHOT.CATALYST_ORG", "STREAM.LIST", "STREAM.NAMES", "DIRECT.GET.CATALYST_ORG", "STREAM.CREATE.OTHER",
			"CONSUMER.CREATE.CATALYST_ORG", "CONSUMER.CREATE.CATALYST_ORG.any", "CONSUMER.DURABLE.CREATE.CATALYST_ORG.any",
			"CONSUMER.LIST.CATALYST_ORG", "CONSUMER.NAMES.CATALYST_ORG", "CONSUMER.PAUSE.CATALYST_ORG.any",
		} {
			if !refusesPublish(t, nc, "$JS.API."+api, nil) {
				t.Errorf("%s asks $JS.API.%s and the bus does not refuse it", a.Name, api)
			}
		}
		if a.Name != "stream-controller" && !refusesPublish(t, nc, "$JS.API.STREAM.UPDATE.CATALYST_ORG", nil) {
			t.Errorf("%s changes the stream and the bus does not refuse it", a.Name)
		}
		for _, d := range own {
			if !refusesPublish(t, nc, "$JS.API.CONSUMER.DELETE.CATALYST_ORG."+d, nil) {
				t.Errorf("%s deletes its durable consumer %s, which holds its position, and the bus does not refuse it", a.Name, d)
			}
		}
	}
}

func takes(pattern, subject string) bool {
	p, s := strings.Split(pattern, "."), strings.Split(subject, ".")
	return len(p) == len(s) && !slices.ContainsFunc(p, func(tok string) bool { return tok != "*" && !slices.Contains(s, tok) }) && p[1] == s[1]
}

// readOnce makes the durable consumer and takes and acknowledges every event of
// its subject; the same consumer, made again, has none left.
func readOnce(t *testing.T, js jetstream.JetStream, account string, cfg jetstream.ConsumerConfig, want uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for range 2 {
		c, err := js.CreateOrUpdateConsumer(ctx, CatalystOrg.Name, cfg)
		if err != nil {
			t.Errorf("%s makes its consumer %s on %s: %v", account, cfg.Durable, cfg.FilterSubject, err)
			return
		}
		for range want {
			m, err := c.Next(jetstream.FetchMaxWait(10 * time.Second))
			if err != nil {
				t.Errorf("%s reads %s: %v", account, cfg.FilterSubject, err)
				return
			}
			if err := m.DoubleAck(ctx); err != nil {
				t.Errorf("%s acknowledges %s: %v", account, cfg.FilterSubject, err)
			}
		}
		want = 0
		if i, err := c.Info(ctx); err != nil || i.NumPending != 0 || i.NumAckPending != 0 {
			t.Errorf("%s: the consumer %s has events left after it read them: %+v, %v", account, cfg.Durable, i, err)
		}
	}
}

// newestOf finds the newest event of a subject as the readers in order do before they read.
func newestOf(t *testing.T, js jetstream.JetStream, account, subject string, want uint64) {
	t.Helper()
	seq, _, err := natsbus.Newest(t.Context(), js, CatalystOrg.Name, subject)
	switch {
	case want == 0 && !errors.Is(err, jetstream.ErrMsgNotFound):
		t.Errorf("%s looks for the newest event of %s, which has none: %d, %v", account, subject, seq, err)
	case want > 0 && (err != nil || seq == 0):
		t.Errorf("%s looks for the newest event of %s: %d, %v", account, subject, seq, err)
	}
}

func readInOrder(t *testing.T, js jetstream.JetStream, account, subject string, want uint64) {
	t.Helper()
	c, err := js.OrderedConsumer(t.Context(), CatalystOrg.Name, jetstream.OrderedConsumerConfig{FilterSubjects: []string{subject}})
	if err != nil {
		t.Errorf("%s reads %s in order: %v", account, subject, err)
		return
	}
	for range want {
		if _, err := c.Next(jetstream.FetchMaxWait(10 * time.Second)); err != nil {
			t.Errorf("%s reads %s in order: %v", account, subject, err)
		}
	}
}

// What the subject of a request allows, its body cannot widen.
func TestTheBodyOfARequestReachesNoOtherSubject(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	nc := b.as(t, "organization-controller")
	const own = "$JS.API.CONSUMER.CREATE.CATALYST_ORG.organization-controller-tenant-created.catalyst.tenant.created"
	for name, config := range map[string]string{
		"another filter":             `"filter_subject":"catalyst.usage.recorded.v1"`,
		"no filter":                  `"description":"all"`,
		"a second list of filters":   `"filter_subject":"catalyst.tenant.created","filter_subjects":["catalyst.usage.recorded.v1"]`,
		"only a list of filters":     `"filter_subjects":["catalyst.usage.recorded.v1","catalyst.tenant.created"]`,
		"events sent to a subject":   `"filter_subject":"catalyst.tenant.created","deliver_subject":"catalyst.billing.order.placed"`,
		"events sent to a wide name": `"filter_subject":"catalyst.tenant.created","deliver_subject":"catalyst.>"`,
	} {
		body := `{"stream_name":"CATALYST_ORG","config":{"durable_name":"organization-controller-tenant-created","name":"organization-controller-tenant-created","ack_policy":"explicit",` + config + `}}`
		reply, err := nc.Request(own, []byte(body), 10*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(string(reply.Data), `"error"`) {
			t.Errorf("%s: the server makes the consumer: %s", name, reply.Data)
		}
	}
}

// A password is good until the server starts with another one.
func TestAServiceWithAnOldPasswordIsRefused(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	for _, c := range [][2]string{{"billing", "pw-billing-e0"}, {"billing", ""}, {"billing", password("auth")}, {"nobody", password("billing")}, {"", ""}} {
		if nc, err := b.dial(c[0], c[1]); err == nil {
			nc.Close()
			t.Errorf("the bus lets %q in with the password %q", c[0], c[1])
		}
	}
	nc := b.as(t, "billing")
	for i, e := range b.env {
		if strings.HasPrefix(e, "BUS_PASSWORD_BILLING=") {
			b.env[i] = `BUS_PASSWORD_BILLING="pw-billing-e2"`
		}
	}
	b.Restart(t)
	if old, err := b.dial("billing", password("billing")); err == nil {
		old.Close()
		t.Error("the bus lets billing in with the password of the epoch before")
	}
	fresh, err := b.dial("billing", "pw-billing-e2")
	if err != nil {
		t.Fatalf("billing signs in with its new password: %v", err)
	}
	fresh.Close()
	deadline := time.Now().Add(10 * time.Second)
	for nc.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if nc.IsConnected() {
		t.Error("the connection with the old password is connected after the restart")
	}
}

// The programs of the platform connect with the client of natsbus: a service
// whose account the bus does not know yet waits, and loses no event.
func TestThePlatformsClientSignsInAndWaitsForItsAccount(t *testing.T) {
	accounts := renderedAccounts(t)
	b := startBus(t, strings.Replace(accounts, `user: "organization-controller"`, `user: "later"`, 1))
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte(password("organization-controller")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATS_USER", "organization-controller")
	t.Setenv("NATS_SIGNIN_FILE", file)

	p, err := natsbus.NewWaitingPublisher(b.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	send := func(d time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		return p.Publish(ctx, natsbus.SubjectTenantDeleted, event(t, "acme"))
	}
	if err := send(2 * time.Second); err == nil {
		t.Fatal("an event of an account that the bus does not know counts as sent")
	}
	if err := os.WriteFile(b.config, []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Reload(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	for err = send(3 * time.Second); err != nil && time.Now().Before(deadline); err = send(3 * time.Second) {
		t.Logf("not yet: %v", err)
	}
	if err != nil {
		t.Fatalf("the event is not sent once the account is there: %v", err)
	}
	if n := b.stored(t, natsbus.SubjectTenantDeleted); n == 0 {
		t.Error("the sent event is not in the stream")
	}
}

// For the one release that brings the accounts, the bus also serves a client
// without one (catalyst-nats.busUnsigned). A signed-in client has its own
// rights alone then too, and the next version's configuration ends the rest.
func TestTheReleaseThatBringsTheAccountsServesUnsignedClients(t *testing.T) {
	accounts := renderedAccounts(t)
	end := strings.LastIndex(accounts, "  ]")
	if end < 0 {
		t.Fatal("the rendered accounts have no end of their list")
	}
	b := startBus(t, accounts[:end]+`    { user: "unsigned", password: "" }`+"\n"+accounts[end:]+"\nno_auth_user: \"unsigned\"\n")
	ended := make(chan struct{})
	nc, err := nats.Connect(b.URL, nats.NoReconnect(), nats.ClosedHandler(func(*nats.Conn) { close(ended) }))
	if err != nil {
		t.Fatalf("a client without an account: %v", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(t.Context(), "catalyst.tenant.created", nil); err != nil {
		t.Errorf("a client without an account publishes: %v", err)
	}
	if !refusesPublish(t, b.as(t, "billing"), "catalyst.tenant.created", nil) {
		t.Error("billing publishes another service's subject while unsigned clients are served")
	}
	readOnce(t, b.js(t, "organization-controller"), "organization-controller", jetstream.ConsumerConfig{
		Durable: "organization-controller-tenant-created", FilterSubject: "catalyst.tenant.created", AckPolicy: jetstream.AckExplicitPolicy}, 1)

	if err := os.WriteFile(b.config, []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Reload(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the reload does not end the connection without an account")
	}
	if nc, err := nats.Connect(b.URL); err == nil {
		nc.Close()
		t.Error("the bus serves a client without an account after the reload")
	}
	// The stream and the position of its reader are those of before.
	if n := b.stored(t, "catalyst.tenant.created"); n != 1 {
		t.Errorf("the stream holds %d events after the reload, want 1", n)
	}
}

// An answer of the server goes to the subject that the request names, and the
// server checks no right on it: such an answer can lie in the stream under a
// subject of another service. It is the server's own text about itself. What an
// account wrote or read never gets there, and no reader takes it for an event.
func TestAnAnswerBringsNoEventToAnotherSubject(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	// catalyst-api listens on this subject without the stream, so an answer to it has a taker.
	const other, durable = "catalyst.provision.completed", "tenant-members-cleanup-catalyst-tenant-deleted"
	forged := `{"specversion":"1.0","type":"order.placed","tenant_id":"acme"}`
	create := `{"stream_name":"CATALYST_ORG","config":{"durable_name":"` + durable + `","name":"` + durable + `","ack_policy":"explicit","filter_subject":"catalyst.tenant.deleted","description":"order.placed"}}`

	nc := b.as(t, "organizations")
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateOrUpdateConsumer(t.Context(), CatalystOrg.Name, jetstream.ConsumerConfig{Durable: durable, FilterSubject: "catalyst.tenant.deleted", AckPolicy: jetstream.AckExplicitPolicy, Description: "order.placed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(t.Context(), "catalyst.tenant.deleted", []byte(forged)); err != nil {
		t.Fatal(err)
	}
	audit := b.as(t, "catalyst-api")
	auditJS, err := jetstream.New(audit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auditJS.Publish(t.Context(), "catalyst.audit.recorded.v1", []byte(forged)); err != nil {
		t.Fatal(err)
	}
	reader, err := auditJS.CreateConsumer(t.Context(), CatalystOrg.Name, jetstream.ConsumerConfig{FilterSubject: "catalyst.audit.recorded.v1"})
	if err != nil {
		t.Fatal(err)
	}
	heard, err := audit.SubscribeSync("catalyst.provision.*")
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		nc            *nats.Conn
		request, body string
	}{
		{nc, "catalyst.tenant.created", forged},
		{nc, "$JS.API.STREAM.INFO.CATALYST_ORG", ""},
		{nc, "$JS.API.CONSUMER.CREATE.CATALYST_ORG." + durable + ".catalyst.tenant.deleted", create},
		{nc, "$JS.API.CONSUMER.INFO.CATALYST_ORG." + durable, ""},
		{nc, "$JS.API.CONSUMER.MSG.NEXT.CATALYST_ORG." + durable, `{"batch":1}`},
		{nc, "$JS.API.CONSUMER.MSG.NEXT.CATALYST_ORG." + durable, `{"batch":5,"expires":200000000}`},
		{audit, "$JS.API.CONSUMER.MSG.NEXT.CATALYST_ORG." + reader.CachedInfo().Name, `{"batch":5,"expires":200000000}`},
	} {
		if err := r.nc.PublishRequest(r.request, other, []byte(r.body)); err != nil {
			t.Fatal(err)
		}
		if err := r.nc.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second) // longer than the request that expires

	for {
		m, err := heard.NextMsg(100 * time.Millisecond)
		if err != nil {
			break
		}
		// An event that was read arrives with the subject it was published on.
		if m.Subject == other && !fromTheServer(m.Data) {
			t.Errorf("a listener takes this for an event of %s: %s", other, m.Data)
		}
	}
	c, err := b.js(t, "organizations").CreateOrUpdateConsumer(t.Context(), CatalystOrg.Name, jetstream.ConsumerConfig{Durable: "tenant-service-catalyst-provision-completed", FilterSubject: other, AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := c.Fetch(20, jetstream.FetchMaxWait(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for m := range batch.Messages() {
		if !fromTheServer(m.Data()) {
			t.Errorf("%s holds an event that its service did not publish: %s", other, m.Data())
		}
	}
}

// fromTheServer says whether a message is an answer of the server, which has no
// field of an event but its own type.
func fromTheServer(data []byte) bool {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return false
	}
	kind, _ := m["type"].(string)
	return m["specversion"] == nil && m["tenant_id"] == nil && m["data"] == nil && (m["type"] == nil || strings.HasPrefix(kind, "io.nats.jetstream."))
}
