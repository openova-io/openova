package main

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// A word that the image does not know is an error: the init container and the
// CronJob of a chart that asks for another release's program must not pass for
// done.
func TestAnUnknownCommandIsAnError(t *testing.T) {
	for _, args := range [][]string{{"move"}, {""}, {moveOrganizations, "now"}, {eraseOldDocuments, eraseOldDocuments}} {
		if code := runCommand(args); code != 1 {
			t.Errorf("%q ends with %d, want 1", args, code)
		}
	}
}

// Whether the move may begin is said in words. Nothing said, or something else,
// is neither.
func TestTheMoveIsTurnedOnInWordsOnly(t *testing.T) {
	for _, said := range []string{"", "yes", "1", "True"} {
		t.Setenv("ORGANIZATIONS_MOVE", said)
		if err := move(t.Context()); err == nil || !strings.Contains(err.Error(), "ORGANIZATIONS_MOVE") {
			t.Errorf("with %q the move says %v", said, err)
		}
	}
}

func TestTheDatabaseBehindTheDocumentsComesFromTheEnvironment(t *testing.T) {
	for name, value := range map[string]string{"HOST": "db", "PORT": "6432", "NAME": "documents", "CREDENTIAL_DIR": "/login", "SSLMODE": "disable"} {
		t.Setenv("DOCUMENTS_DB_"+name, value)
	}
	want := store.Database{Host: "db", Port: "6432", Name: "documents", CredentialDir: "/login", SSLMode: "disable"}
	if got := documentsDatabase(); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// A process that is told that the Organizations have moved answers what it has
// begun, takes nothing new and ends with an error, so that its Pod starts again.
func TestTheServiceEndsWhenTheOrganizationsHaveMoved(t *testing.T) {
	began, goOn := make(chan struct{}), make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	s := &startup{served: served, server: &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { close(began); <-goOn })}}
	go func() { served <- s.server.Serve(ln) }()

	answered := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			err = resp.Body.Close()
		}
		answered <- err
	}()
	<-began
	moved, ended := make(chan struct{}), make(chan error, 1)
	go func() { ended <- s.untilMoved(moved) }()
	select {
	case err := <-ended:
		t.Fatalf("the service ended before anything moved: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(moved)
	for refused := false; !refused; { // until the port is closed
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if refused = err != nil; !refused {
			_ = conn.Close()
		}
	}
	select {
	case err := <-ended:
		t.Fatalf("the service ended while a request was under way: %v", err)
	default:
	}
	close(goOn)
	if err := <-answered; err != nil {
		t.Errorf("the request under way: %v", err)
	}
	if err := <-ended; !errors.Is(err, errMovedAway) {
		t.Errorf("the service ends with %v, want %v", err, errMovedAway)
	}
}
