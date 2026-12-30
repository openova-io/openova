package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/trustroot"
)

// cluster answers kubectl and node-exec calls for a set of contexts; bad names the
// contexts whose OpenBao still runs the Shamir seal.
type cluster struct {
	bad   map[string]bool
	calls []string
}

func (c *cluster) run(_ io.Reader, stdout io.Writer, argv ...string) error {
	c.calls = append(c.calls, strings.Join(argv, " "))
	if argv[0] == "nx" {
		_, err := io.WriteString(stdout, "Encryption Status: Enabled\nCurrent Rotation Stage: reencrypt_finished\nServer Encryption Hashes: All hashes match\n")
		return err
	}
	ctx := ""
	rest := argv[3:]
	if len(rest) > 1 && rest[0] == "--context" {
		ctx, rest = rest[1], rest[2:]
	}
	cmd := strings.Join(rest, " ")
	out := ""
	switch {
	case strings.HasPrefix(cmd, "get nodes"):
		out = fmt.Sprintf(`{"items":[{"metadata":{"name":"%s-s0","annotations":{%q:"reencrypt_finished-h"}}}]}`, ctx, trustroot.EncryptHashAnnotation)
	case strings.HasPrefix(cmd, "-n openbao get statefulset"):
		out = "1"
	case strings.HasPrefix(cmd, "-n openbao get secret"):
		out = ""
	case strings.HasPrefix(cmd, "-n openbao exec openbao-0"):
		typ := "static"
		if c.bad[ctx] {
			typ = "shamir"
		}
		out = fmt.Sprintf(`{"type":%q,"initialized":true,"sealed":false,"version":"2.7.2"}`, typ)
	default:
		return fmt.Errorf("unexpected %q", cmd)
	}
	_, err := io.WriteString(stdout, out)
	return err
}

func TestRunPassesWhenEveryContextIsMigrated(t *testing.T) {
	c := &cluster{}
	var out, errb bytes.Buffer
	if code := run([]string{"-node-exec", "nx", "kc", "r1", "r2"}, &out, &errb, c.run); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errb.String())
	}
	for _, want := range []string{"PASS r1: etcd encryption status on r1-s0", "PASS r2: openbao seal and version on openbao-0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(strings.Join(c.calls, "\n"), "kubectl --kubeconfig kc --context r2 -n openbao get secret openbao-root-token") {
		t.Errorf("r2 was not read with its context: %v", c.calls)
	}
}

func TestRunFailsWhenOneContextIsNotMigrated(t *testing.T) {
	c := &cluster{bad: map[string]bool{"r2": true}}
	var out, errb bytes.Buffer
	if code := run([]string{"kc", "r1", "r2"}, &out, &errb, c.run); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), `FAIL r2: openbao seal and version on openbao-0: seal type is "shamir"`) {
		t.Errorf("output lacks the failure:\n%s", out.String())
	}
	for _, call := range c.calls {
		if strings.HasPrefix(call, "nx ") {
			t.Fatalf("node-exec ran without -node-exec: %s", call)
		}
	}
}

func TestRunUsesTheCurrentContextWhenNoneIsNamed(t *testing.T) {
	c := &cluster{}
	var out, errb bytes.Buffer
	if code := run([]string{"kc"}, &out, &errb, c.run); code != 0 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if strings.Contains(strings.Join(c.calls, "\n"), "--context") || !strings.Contains(out.String(), "PASS current context") {
		t.Fatalf("calls %v\n%s", c.calls, out.String())
	}
}

func TestRunUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(nil, &out, &errb, (&cluster{}).run); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if code := run([]string{"-bogus"}, &out, &errb, (&cluster{}).run); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}
