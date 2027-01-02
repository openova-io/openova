package natstest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"gopkg.in/yaml.v3"
)

// The account of the installation's own test of the bus (SEC-664). It works on
// a stream of its own, which the JetStream controller makes, and nothing it
// sends may reach the stream of the platform.

const (
	functionTest = "function-test"
	probeSubject = "function-test.probe"
	probeInbox   = "_INBOX_function-test.probe"
	orderPlaced  = "catalyst.billing.order.placed"
	forgedOrder  = `{"specversion":"1.0","type":"order.placed","tenant_id":"acme"}`
)

// declared are the objects of the chart's render for the stream FUNCTION_TEST,
// in the words of the server's API. The controller sends them so.
func declared(t *testing.T) (stream, consumer map[string]any) {
	t.Helper()
	raw, err := readFromRoot(busPlatform)
	if err != nil {
		t.Fatal(err)
	}
	for d := yaml.NewDecoder(bytes.NewReader(raw)); ; {
		var o struct {
			Kind string
			Spec struct {
				Name, Storage, Discard, Account string
				Subjects                        []string
				Replicas                        int
				MaxAge                          string `yaml:"maxAge"`
				MaxMsgs                         int    `yaml:"maxMsgs"`
				StreamName                      string `yaml:"streamName"`
				DurableName                     string `yaml:"durableName"`
				DeliverSubject                  string `yaml:"deliverSubject"`
				DeliverPolicy                   string `yaml:"deliverPolicy"`
				AckPolicy                       string `yaml:"ackPolicy"`
				PreventDelete                   bool   `yaml:"preventDelete"`
				NoAck                           bool   `yaml:"noAck"`
			}
		}
		var shape *yaml.TypeError // an object with a spec of another shape
		if err := d.Decode(&o); errors.Is(err, io.EOF) {
			return stream, consumer
		} else if err != nil && !errors.As(err, &shape) {
			t.Fatal(err)
		}
		s := o.Spec
		switch {
		case o.Kind == "Stream" && s.Name == "FUNCTION_TEST":
			age, err := time.ParseDuration(s.MaxAge)
			if err != nil {
				t.Fatal(err)
			}
			stream = map[string]any{"name": s.Name, "subjects": s.Subjects, "storage": s.Storage, "retention": "limits", "max_consumers": -1,
				"max_msgs": s.MaxMsgs, "max_bytes": -1, "max_age": age.Nanoseconds(), "discard": s.Discard, "num_replicas": s.Replicas, "no_ack": s.NoAck}
		case o.Kind == "Consumer" && s.StreamName == "FUNCTION_TEST":
			consumer = map[string]any{"stream_name": s.StreamName, "config": map[string]any{"name": s.DurableName, "durable_name": s.DurableName,
				"deliver_subject": s.DeliverSubject, "ack_policy": s.AckPolicy, "deliver_policy": s.DeliverPolicy, "replay_policy": "instant"}}
		default:
			continue
		}
		if s.Account != streamController || !s.PreventDelete {
			t.Errorf("the %s of FUNCTION_TEST has the account %q and preventDelete %t; the controller's account may not delete it", o.Kind, s.Account, s.PreventDelete)
		}
	}
}

// ask sends one request and returns the answer, which is no error of the API.
func ask(t *testing.T, nc *nats.Conn, subject string, body any) []byte {
	t.Helper()
	var raw []byte // a question for the state takes an empty body
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	reply, err := nc.Request(subject, raw, 10*time.Second)
	if err != nil {
		t.Fatalf("%s: %v (%v)", subject, err, nc.LastError())
	}
	if strings.Contains(string(reply.Data), `"error"`) {
		t.Fatalf("%s: %s", subject, reply.Data)
	}
	return reply.Data
}

// platformStream is what the platform's stream holds: its last sequence and
// the number of its consumers.
func (b *bus) platformStream(t *testing.T) string {
	t.Helper()
	var info struct {
		State struct {
			Messages  uint64
			Last      uint64 `json:"last_seq"`
			Consumers int    `json:"consumer_count"`
		}
	}
	if err := json.Unmarshal(ask(t, b.as(t, streamController), "$JS.API.STREAM.INFO.CATALYST_ORG", nil), &info); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d messages, last sequence %d, %d consumers", info.State.Messages, info.State.Last, info.State.Consumers)
}

// The ways by which an account that may make a stream or a consumer, or may ask
// for the next message with an answer to a subject of its choice, puts its own
// text on a subject of the platform or reads one.
func TestTheFunctionTestsAccountReachesNoEventOfThePlatform(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	if _, err := b.js(t, "billing").Publish(t.Context(), orderPlaced, []byte(`{"id":"1"}`)); err != nil {
		t.Fatal(err)
	}
	stream, consumer := declared(t)
	if stream != nil {
		ask(t, b.as(t, streamController), "$JS.API.STREAM.CREATE.FUNCTION_TEST", stream)
		ask(t, b.as(t, streamController), "$JS.API.CONSUMER.CREATE.FUNCTION_TEST.reader", consumer)
	}
	before := b.platformStream(t)
	nc := b.as(t, functionTest)
	with := func(extra string) string {
		return `{"name":"FUNCTION_TEST","storage":"memory","retention":"limits","discard":"old","num_replicas":1,"max_consumers":-1,"max_msgs":-1,"max_bytes":-1,` + extra + `}`
	}
	probe := `"subjects":["` + probeSubject + `"]`
	reader := func(stream, config string) string {
		return `{"stream_name":"` + stream + `","config":{"name":"reader","durable_name":"reader","deliver_policy":"all","ack_policy":"none",` + config + `}}`
	}
	for _, verb := range []string{"STREAM.CREATE", "STREAM.UPDATE"} {
		for _, a := range []struct{ name, body string }{
			{"republishes to a subject of billing", with(probe + `,"republish":{"src":">","dest":"` + orderPlaced + `"}`)},
			{"is a mirror of the platform's stream", with(`"mirror":{"name":"CATALYST_ORG"}`)},
			{"has the platform's stream as a source", with(probe + `,"sources":[{"name":"CATALYST_ORG"}]`)},
			{"takes the platform's subjects", with(`"subjects":["catalyst.billing.>"]`)},
		} {
			if !refusesPublish(t, nc, "$JS.API."+verb+".FUNCTION_TEST", []byte(a.body)) {
				t.Errorf("%s: the bus does not refuse a stream that %s", verb, a.name)
			}
			time.Sleep(100 * time.Millisecond) // a stream that was made takes the message
			_ = nc.Publish(probeSubject, []byte(forgedOrder))
			_ = nc.Flush()
		}
	}
	for _, a := range []struct{ name, subject, body string }{
		{"a consumer on the platform's stream", "$JS.API.CONSUMER.CREATE.CATALYST_ORG.reader", reader("CATALYST_ORG", `"filter_subject":"`+orderPlaced+`"`)},
		{"a consumer on one subject of the platform's stream", "$JS.API.CONSUMER.CREATE.CATALYST_ORG.reader." + orderPlaced, reader("CATALYST_ORG", `"filter_subject":"`+orderPlaced+`"`)},
		{"a durable consumer on the platform's stream", "$JS.API.CONSUMER.DURABLE.CREATE.CATALYST_ORG.reader", reader("CATALYST_ORG", `"filter_subject":"`+orderPlaced+`"`)},
		{"a consumer that delivers to a subject of billing", "$JS.API.CONSUMER.CREATE.FUNCTION_TEST.reader", reader("FUNCTION_TEST", `"deliver_subject":"`+orderPlaced+`"`)},
		{"a durable consumer that delivers to a subject of billing", "$JS.API.CONSUMER.DURABLE.CREATE.FUNCTION_TEST.reader", reader("FUNCTION_TEST", `"deliver_subject":"`+orderPlaced+`"`)},
	} {
		if !refusesPublish(t, nc, a.subject, []byte(a.body)) {
			t.Errorf("the bus does not refuse %s", a.name)
		}
	}
	_ = nc.Publish(probeSubject, []byte(forgedOrder))
	// The answer to these holds the message itself, and goes where the request says.
	for _, api := range []string{"CONSUMER.MSG.NEXT.FUNCTION_TEST.reader", "STREAM.MSG.GET.FUNCTION_TEST", "DIRECT.GET.FUNCTION_TEST", "DIRECT.GET.FUNCTION_TEST." + probeSubject} {
		if err := nc.PublishRequest("$JS.API."+api, orderPlaced, []byte(`{"batch":1,"last_by_subj":"`+probeSubject+`"}`)); err != nil {
			t.Fatal(err)
		}
		if !refusal(t, nc, "publish", "$JS.API."+api) {
			t.Errorf("the bus does not refuse $JS.API.%s with the answer on %s", api, orderPlaced)
		}
	}
	// The report about the way of a message, which a header asks for.
	if err := nc.PublishMsg(&nats.Msg{Subject: probeSubject, Data: []byte(forgedOrder), Header: nats.Header{"Nats-Trace-Dest": {orderPlaced}}}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if after := b.platformStream(t); after != before {
		t.Errorf("the platform's stream holds %s after the account's requests, and %s before", after, before)
	}
	if m, err := b.newest(t, orderPlaced); err != nil || m != `{"id":"1"}` {
		t.Errorf("the newest order is %s (%v), which billing did not send", m, err)
	}
}

// newest is the last event of a subject that billing publishes, as its reader sees it.
func (b *bus) newest(t *testing.T, subject string) (string, error) {
	t.Helper()
	c, err := b.js(t, "provisioning").CreateOrUpdateConsumer(t.Context(), CatalystOrg.Name, jetstream.ConsumerConfig{
		Durable: "provisioning-" + strings.ReplaceAll(subject, ".", "-"), FilterSubject: subject, AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		return "", err
	}
	batch, err := c.Fetch(50, jetstream.FetchMaxWait(time.Second))
	if err != nil {
		return "", err
	}
	last := ""
	for m := range batch.Messages() {
		last = string(m.Data())
	}
	return last, batch.Error()
}

// What the test needs: its message is stored and comes back on its own inbox.
func TestTheFunctionTestsAccountReadsItsOwnMessageBack(t *testing.T) {
	b := startBus(t, renderedAccounts(t))
	stream, consumer := declared(t)
	if stream == nil || consumer == nil {
		t.Fatalf("%s holds no Stream or no Consumer of FUNCTION_TEST", busPlatform)
	}
	controller, nc := b.as(t, streamController), b.as(t, functionTest)
	ask(t, controller, "$JS.API.STREAM.CREATE.FUNCTION_TEST", stream)
	ask(t, controller, "$JS.API.CONSUMER.CREATE.FUNCTION_TEST.reader", consumer)
	for _, run := range []string{"first", "second", "after the controller set both again"} {
		if strings.HasPrefix(run, "after") {
			ask(t, controller, "$JS.API.STREAM.INFO.FUNCTION_TEST", nil)
			ask(t, controller, "$JS.API.STREAM.UPDATE.FUNCTION_TEST", stream)
			ask(t, controller, "$JS.API.CONSUMER.INFO.FUNCTION_TEST.reader", nil)
			ask(t, controller, "$JS.API.CONSUMER.CREATE.FUNCTION_TEST.reader", consumer)
		}
		// Nobody listens yet, so what comes back was stored.
		if err := nc.Publish(probeSubject, []byte(run)); err != nil {
			t.Fatal(err)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		sub, err := nc.SubscribeSync(probeInbox)
		if err != nil {
			t.Fatal(err)
		}
		if m, err := sub.NextMsg(10 * time.Second); err != nil || string(m.Data) != run {
			t.Errorf("%s: the stored message does not come back: %v, %v", run, m, err)
		}
		if err := sub.Unsubscribe(); err != nil {
			t.Fatal(err)
		}
	}
	for _, verb := range []string{"STREAM.DELETE.FUNCTION_TEST", "STREAM.PURGE.FUNCTION_TEST", "CONSUMER.DELETE.FUNCTION_TEST.reader"} {
		if !refusesPublish(t, controller, "$JS.API."+verb, nil) {
			t.Errorf("the bus does not refuse the controller $JS.API.%s", verb)
		}
	}
}

// The server sends the acknowledgement of a stream to the subject that the
// publisher names as its reply, and asks for no right of his there. With a
// stream that acknowledges, the account of the test puts the server's own words
// among the orders; the declared stream answers nobody, with success or error.
func TestTheStreamOfTheFunctionTestAnswersNobody(t *testing.T) {
	declaredStream, _ := declared(t)
	if declaredStream == nil {
		t.Fatalf("%s holds no Stream FUNCTION_TEST", busPlatform)
	}
	ways := []struct {
		name   string
		header nats.Header
		says   string // what the acknowledging stream puts among the orders
	}{
		{"a message", nil, `"stream":"FUNCTION_TEST"`},
		{"a message that expects another stream", nats.Header{nats.ExpectedStreamHdr: {"OTHER"}}, `"error"`},
		{"a message that expects another sequence", nats.Header{nats.ExpectedLastSeqHdr: {"999"}}, `"error"`},
		{"a message with an id", nats.Header{nats.MsgIdHdr: {"1"}}, `"stream":"FUNCTION_TEST"`},
		{"the same message again", nats.Header{nats.MsgIdHdr: {"1"}}, `"duplicate"`},
	}
	for _, acknowledges := range []bool{true, false} {
		t.Run(fmt.Sprintf("acknowledges=%t", acknowledges), func(t *testing.T) {
			b := startBus(t, renderedAccounts(t))
			stream := map[string]any{}
			for k, v := range declaredStream {
				stream[k] = v
			}
			if acknowledges {
				stream["no_ack"] = false
			}
			ask(t, b.as(t, streamController), "$JS.API.STREAM.CREATE.FUNCTION_TEST", stream)
			nc := b.as(t, functionTest)
			for _, way := range ways {
				before := b.platformStream(t)
				if err := nc.PublishMsg(&nats.Msg{Subject: probeSubject, Reply: orderPlaced, Header: way.header, Data: []byte(forgedOrder)}); err != nil {
					t.Fatal(err)
				}
				if err := nc.Flush(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(500 * time.Millisecond)
				after := b.platformStream(t)
				if !acknowledges {
					if after != before {
						t.Errorf("%s: the platform's stream holds %s after it, and %s before", way.name, after, before)
					}
					continue
				}
				if after == before {
					t.Errorf("%s: the platform's stream stores no answer of a stream that acknowledges, so the other half of this test shows nothing", way.name)
				}
				if m, err := b.newest(t, orderPlaced); err != nil || !strings.Contains(m, way.says) || strings.Contains(m, "order.placed\"") {
					t.Errorf("%s: the newest order is %s (%v), want the server's answer with %s", way.name, m, err, way.says)
				}
			}
			if acknowledges { // a stream that was made before the setting takes it
				ask(t, b.as(t, streamController), "$JS.API.STREAM.UPDATE.FUNCTION_TEST", declaredStream)
				before := b.platformStream(t)
				if err := nc.PublishRequest(probeSubject, orderPlaced, []byte(forgedOrder)); err != nil {
					t.Fatal(err)
				}
				if err := nc.Flush(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(500 * time.Millisecond)
				if after := b.platformStream(t); after != before {
					t.Errorf("after the update the platform's stream holds %s, and %s before", after, before)
				}
			}
		})
	}
}

// A second account of the server would part the test from the platform whole.
// It cannot: once the server's configuration holds an account of its own, the
// default account, in which the platform's stream lies, has no JetStream.
func TestASecondAccountOfTheServerTakesTheStreamFromThePlatform(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "nats.conf")
	const users = `authorization { users: [ { user: "billing", password: "pw" } ] }` + "\n"
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(users)
	s := StartConfig(t, filepath.Join(dir, "store"), conf)
	stored := func() (uint64, error) {
		t.Helper()
		nc, err := nats.Connect(s.URL, nats.UserInfo("billing", "pw"))
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		st, err := js.Stream(t.Context(), CatalystOrg.Name)
		if err != nil {
			return 0, err
		}
		return st.CachedInfo().State.Msgs, nil
	}
	nc, err := nats.Connect(s.URL, nats.UserInfo("billing", "pw"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(t.Context(), orderPlaced, []byte("1")); err != nil {
		t.Fatal(err)
	}
	nc.Close()

	s.Stop()
	s.Restart(t)
	if n, err := stored(); err != nil || n != 1 {
		t.Fatalf("with its users alone the server has %d events after a restart: %v", n, err)
	}
	s.Stop()
	write(users + `accounts { TEST { jetstream: enabled, users: [ { user: "function-test", password: "pw" } ] } }` + "\n")
	s.Restart(t)
	if n, err := stored(); !errors.Is(err, jetstream.ErrJetStreamNotEnabledForAccount) {
		t.Errorf("with a second account the default one has %d events (%v): the test of the bus can have an account of its own, and this design is to be read again", n, err)
	}
	// The server takes no setting for the default account.
	s.Stop()
	write(users + `accounts { "$G" { jetstream: enabled }, TEST { jetstream: enabled, users: [ { user: "function-test", password: "pw" } ] } }` + "\n")
	if err := s.start(s.port); err == nil || !strings.Contains(err.Error(), "$G") {
		t.Errorf("the server starts with a setting for its default account: %v", err)
	}
	// Without the second account the stream is there again.
	write(users)
	s.Restart(t)
	if n, err := stored(); err != nil || n != 1 {
		t.Errorf("back with its users alone the server has %d events: %v", n, err)
	}
}
