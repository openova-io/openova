package handlers

// given_up_test.go: an event whose last delivery the program does not survive.

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

const givenUpBroker = "PROVISIONING_TEST_GIVEN_UP_BROKER"

func removals(t *testing.T, conn *events.NATSConn) *events.MultiSubscriber {
	t.Helper()
	s, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{NATS: conn, Group: "provisioning", EventTypes: []string{"tenant.deleted"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestGivenUp_TheProgramThatEnds is the program of the test below: it ends while
// it handles the last delivery. Alone it has nothing to do, and it is no skipped
// test: the round of this service refuses one.
func TestGivenUp_TheProgramThatEnds(t *testing.T) {
	url := os.Getenv(givenUpBroker)
	if url == "" {
		return
	}
	conn, err := events.ConnectNATS(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = removals(t, conn).Subscribe(context.Background(), func(*events.Event) error {
		os.Exit(7)
		return nil
	})
}

// The program ends in the last delivery of an event. The one that runs next
// writes the line that names the event, once, and does not handle the event again.
func TestGivenUp_OnABroker_AProgramThatEndsInTheLastTryLeavesTheLine(t *testing.T) {
	needsBroker(t)
	t.Setenv("EVENTS_NATS_MAX_DELIVER", "1")
	h := &Handler{Jobs: newMemJobs(), Provisions: newMemProvisions(), Outbox: &memOutbox{}}
	server, conn, stream := realBroker(t, h)
	removal := tenantDeletedEvent(t, time.Now())
	if err := h.Producer.Publish(context.Background(), "", removal); err != nil {
		t.Fatal(err)
	}
	program := exec.Command(os.Args[0], "-test.run=^TestGivenUp_TheProgramThatEnds$") // #nosec G204 -- this test program itself
	program.Env = append(os.Environ(), givenUpBroker+"=nats://127.0.0.1:"+server.port)
	out, err := program.CombinedOutput()
	if ended := new(exec.ExitError); !errors.As(err, &ended) || ended.ExitCode() != 7 {
		t.Fatalf("the program did not end in the delivery: %v\n%s", err, out)
	}

	was, log := slog.Default(), &natsLog{}
	t.Cleanup(func() { slog.SetDefault(was) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(log, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = removals(t, conn).Subscribe(ctx, func(*events.Event) error {
			t.Error("the event is handled once more than it may be")
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	lines := func() (n int) {
		for _, line := range strings.Split(log.String(), "\n") {
			if strings.Contains(line, `"level":"ERROR"`) && strings.Contains(line, "given up") &&
				strings.Contains(line, removal.ID) && strings.Contains(line, removal.TenantID) && strings.Contains(line, "tenant.deleted") {
				n++
			}
		}
		return n
	}
	for end := time.Now().Add(60 * time.Second); lines() == 0; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no line names the event that was given up:\n%s", log)
		}
	}
	eventually(t, "the event is not delivered any more", func() bool {
		consumer, err := stream.Consumer(ctx, "provisioning-catalyst-tenant-deleted")
		if err != nil {
			t.Fatal(err)
		}
		info, err := consumer.Info(ctx)
		return err == nil && info.NumAckPending == 0
	})
	if n := lines(); n != 1 {
		t.Errorf("%d lines name the event, want 1", n)
	}
}
