package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// TestDispatch: a missing or unknown subcommand fails with exit code 1 and
// a result line; a known one ends with its own evidence, error and code.
func TestDispatch(t *testing.T) {
	subcommands["probe"] = func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
		if len(args) == 1 && args[0] == "--retry" {
			return []string{"tried"}, errors.Join(errors.New("probe"), ops.Transient(errors.New("no answer")))
		}
		return []string{"ran " + args[0]}, nil
	}
	defer delete(subcommands, "probe")
	for _, c := range []struct {
		args []string
		code int
		line string
	}{
		{nil, 1, `{"command":"","result":"failed","evidence":[],"error":"usage: sovereign-ops <subcommand> [flags]; subcommands: [probe release-build release-refs seed-repo sovereign-object]"}`},
		{[]string{"no-such"}, 1, `{"command":"no-such","result":"failed","evidence":[],"error":"unknown subcommand \"no-such\"; subcommands: [probe release-build release-refs seed-repo sovereign-object]"}`},
		{[]string{"seed-repo"}, 1, `{"command":"seed-repo","result":"failed","evidence":[],"error":"usage: seed-repo --region <id> --git-url <url> --git-token-file <file> [--repo <owner>/<name>]"}`},
		{[]string{"sovereign-object", "x"}, 1, `{"command":"sovereign-object","result":"failed","evidence":[],"error":"usage: sovereign-object"}`},
		{[]string{"release-build", "--version", "1.0.0"}, 1, `{"command":"release-build","result":"failed","evidence":[],"error":"usage: release-build --commit <sha> --version <V> [--channel stable|candidate|edge] [--out <dir>] [--repo <checkout>] [--values <file>[+<file>]] [--upgrade-from <range>] (both repeatable) [--kit-only]"}`},
		{[]string{"probe", "x"}, 0, `{"command":"probe","result":"success","evidence":["ran x"],"error":""}`},
		{[]string{"probe", "--retry"}, 75, `{"command":"probe","result":"failed","evidence":["tried"],"error":"probe\ntransient: no answer"}`},
	} {
		var out bytes.Buffer
		if code := run(context.Background(), c.args, &out, io.Discard, ""); code != c.code || out.String() != c.line+"\n" {
			t.Fatalf("%q: exit code %d, line %s; want %d, %s", c.args, code, out.String(), c.code, c.line)
		}
	}
}
