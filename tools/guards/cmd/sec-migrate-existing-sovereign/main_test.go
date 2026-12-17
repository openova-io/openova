package main

import (
	"bytes"
	"crypto/rand"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

// TestNewDepsWiresTheRealWorld holds the wiring of main: the real command runner, the real
// port-forward, clock and randomness, and a bounded HTTP client.
func TestNewDepsWiresTheRealWorld(t *testing.T) {
	var out bytes.Buffer
	d := newDeps(&out)
	same := func(a, b any) bool { return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer() }
	switch {
	case !same(d.run, trustroot.Runner(trustroot.Exec)):
		t.Error("run is not trustroot.Exec")
	case !same(d.forward, portForward):
		t.Error("forward is not portForward")
	case !same(d.sleep, time.Sleep) || !same(d.now, time.Now):
		t.Error("the clock is not the real one")
	case d.rand != rand.Reader:
		t.Error("rand is not crypto/rand")
	case d.hc == nil || d.hc.Timeout != 10*time.Minute:
		t.Error("the HTTP client is not bounded at 10 minutes")
	case d.out != &out:
		t.Error("out is not the writer given")
	}
}

// TestRunRefusesBeforeAnyCall: a command line that is refused reaches no tool at all.
func TestRunRefusesBeforeAnyCall(t *testing.T) {
	d := deps{run: func(_ io.Reader, _ io.Writer, argv ...string) error {
		t.Errorf("a refused command line ran %q", argv)
		return nil
	}}
	for _, args := range [][]string{nil, {"-region", "r1"}, {"-help"}} {
		var errb bytes.Buffer
		d.out = &errb
		if code := run(args, &errb, d); code != 2 || !strings.Contains(errb.String(), "-kubeconfig") {
			t.Errorf("%q: exit %d, want 2 with the usage:\n%s", args, code, errb.String())
		}
	}
}
