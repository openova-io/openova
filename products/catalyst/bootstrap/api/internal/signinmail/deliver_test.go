package signinmail

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// TestDeliver_PanicKeepsTheCode: a panic in the send is an unknown outcome. It
// does not end the process, and its value is told to nobody.
func TestDeliver_PanicKeepsTheCode(t *testing.T) {
	var logs bytes.Buffer
	err := Deliver(slog.New(slog.NewTextHandler(&logs, nil)),
		func(to, pin string) error { panic(errors.New(to + " " + pin)) },
		"owner@example.org", "481516", "request-1",
		func() { t.Error("the code is taken back") })
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("error %v, want ErrUnconfirmed", err)
	}
	told := logs.String() + err.Error()
	if !strings.Contains(told, "*errors.errorString") || !strings.Contains(told, "request-1") {
		t.Errorf("told %q, want the type of the panic and the request", told)
	}
	if strings.Contains(told, "481516") || strings.Contains(told, "owner@") {
		t.Error("the value of the panic is told")
	}
}
