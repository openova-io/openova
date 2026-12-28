package natsbus

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// serveBroker answers one NATS client on ln as a broker with one stream does:
// it confirms every message and sends the message's id to ids.
func serveBroker(ln net.Listener, ids chan<- string) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprint(conn, `INFO {"server_id":"t","version":"2.10.0","proto":1,"headers":true,"max_payload":1048576}`+"\r\n")
	in, sid := bufio.NewReader(conn), ""
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "PING":
			_, _ = fmt.Fprint(conn, "PONG\r\n")
		case "SUB": // the client's one inbox for replies
			sid = f[len(f)-1]
		case "HPUB": // subject, reply, length of the header, length of all
			header, _ := strconv.Atoi(f[3])
			all, _ := strconv.Atoi(f[4])
			body := make([]byte, all+2)
			if _, err := io.ReadFull(in, body); err != nil {
				return
			}
			for _, h := range strings.Split(string(body[:header]), "\r\n") {
				if id, ok := strings.CutPrefix(h, "Nats-Msg-Id: "); ok {
					ids <- id
				}
			}
			ack := `{"stream":"CATALYST_ORG","seq":1}`
			_, _ = fmt.Fprintf(conn, "MSG %s %s %d\r\n%s\r\n", f[2], sid, len(ack), ack)
		}
	}
}

// TestPublisher_BrokerDownAtStart_IsReachedLater: a controller that starts
// while the message system is down, and asks for the retry, has a publisher all the same. Until the
// message system is there a publish answers with an error; afterwards it is
// confirmed, without a restart of the controller, and carries the event's id.
func TestPublisher_BrokerDownAtStart_IsReachedLater(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	if p, err := NewPublisher("nats://" + addr); err == nil {
		p.Close()
		t.Error("a caller that does not ask for the retry must hear that the message system is down")
	}
	p, err := NewPublisher("nats://"+addr, nats.RetryOnFailedConnect(true))
	if err != nil {
		t.Fatalf("a message system that is down at the start is no error with the retry: %v", err)
	}
	defer p.Close()
	ev, err := NewEvent("tenant.deleted", "test", "acme", map[string]string{"slug": "acme"})
	if err != nil {
		t.Fatal(err)
	}
	publish := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return p.Publish(ctx, SubjectTenantDeleted, ev)
	}
	if err := publish(); err == nil {
		t.Fatal("a publish without a message system must return an error")
	}

	if ln, err = net.Listen("tcp", addr); err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	defer func() { _ = ln.Close() }()
	ids := make(chan string, 10)
	go serveBroker(ln, ids)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err = publish(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the message system is there now: %v", err)
		}
	}
	if id := <-ids; id != ev.ID {
		t.Errorf("message id = %q, want the event's id %q", id, ev.ID)
	}
}

// TestPublisher_UnusableAddress: an address that can never work is an error of
// NewPublisher, and what it returns with it still answers every publish with an
// error, so a caller that keeps it never takes an event for sent.
func TestPublisher_UnusableAddress(t *testing.T) {
	t.Parallel()
	p, err := NewPublisher("nats://%zz")
	if err == nil {
		t.Fatal("want an error")
	}
	defer p.Close()
	if err := p.Publish(context.Background(), SubjectTenantDeleted, &Event{ID: "1"}); err == nil {
		t.Error("a publisher that was never set up must not report an event as sent")
	}
}
