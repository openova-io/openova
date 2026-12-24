package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	goodJob  = `{"kind":"Job","metadata":{"name":"openbao-db-bind-0123456789","namespace":"billing","labels":{"app.kubernetes.io/name":"openbao-db-binder","secrets.openova.io/db-cluster":"billing-pg"}},"spec":{"backoffLimit":2147483647,"template":{"spec":{"restartPolicy":"OnFailure"}}}}`
	goodRule = `{"kind":"CiliumNetworkPolicy","metadata":{"name":"billing-pg-openbao-db-engine","namespace":"billing"},"spec":{"endpointSelector":{"matchLabels":{"cnpg.io/cluster":"billing-pg"}},"enableDefaultDeny":{"ingress":false},"ingress":[{"fromEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"openbao","app.kubernetes.io/name":"openbao","component":"server"}}],"toPorts":[{"ports":[{"port":"5432","protocol":"TCP"}]}]}]}}`
	otherJob = `{"kind":"Job","metadata":{"name":"migrate","namespace":"billing"},"spec":{"backoffLimit":3,"template":{"spec":{"restartPolicy":"Never"}}}}`
)

// judged writes one release render of the lines and runs the guard on it.
func judged(t *testing.T, lines ...string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "001.bp-billing.billing.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	code := run([]string{"-render", dir}, &out, &errw)
	return code, out.String() + errw.String()
}

func TestBoundDatabase(t *testing.T) {
	const noRule = "lets the OpenBao server pods reach"
	swap := func(s, from, to string) string {
		t.Helper()
		if !strings.Contains(s, from) {
			t.Fatalf("the case changes nothing: %q is not in the object", from)
		}
		return strings.Replace(s, from, to, 1)
	}
	cases := []struct {
		name  string
		lines []string
		code  int
		says  string
	}{
		{"a line that is not JSON", []string{"---", goodRule, goodJob}, 2, "not a JSON object"},
		{"admitted, other objects ignored", []string{"null", "", otherJob, goodRule, goodJob}, 0, "1 database-binding Jobs"},
		{"namespace taken from the release", []string{swap(goodRule, `,"namespace":"billing"`, ""), swap(goodJob, `,"namespace":"billing"`, "")}, 0, "PASS"},
		{"no rule", []string{goodJob}, 1, noRule},
		{"a plain NetworkPolicy is not enough", []string{`{"kind":"NetworkPolicy","metadata":{"name":"x","namespace":"billing"},"spec":{"podSelector":{}}}`, goodJob}, 1, noRule},
		{"rule in another namespace", []string{swap(goodRule, `"namespace":"billing"}`, `"namespace":"other"}`), goodJob}, 1, noRule},
		{"rule for another Cluster", []string{swap(goodRule, `"cnpg.io/cluster":"billing-pg"`, `"cnpg.io/cluster":"other-pg"`), goodJob}, 1, noRule},
		{"rule for the poolers", []string{swap(goodRule, `"cnpg.io/cluster":"billing-pg"`, `"cnpg.io/cluster":"billing-pg","cnpg.io/podRole":"pooler"`), goodJob}, 1, noRule},
		{"rule for another peer", []string{swap(goodRule, `"component":"server"`, `"component":"webhook"`), goodJob}, 1, noRule},
		{"rule on another port", []string{swap(goodRule, `"5432"`, `"8000"`), goodJob}, 1, noRule},
		{"rule that starts a default deny", []string{swap(goodRule, `"enableDefaultDeny":{"ingress":false},`, ""), goodJob}, 1, noRule},
		{"Job without its Cluster", []string{goodRule, swap(goodJob, `,"secrets.openova.io/db-cluster":"billing-pg"`, "")}, 1, "which database it binds"},
		{"Job with ten attempts", []string{goodRule, swap(goodJob, `2147483647`, `10`)}, 1, "gives up"},
		{"Job without a backoffLimit", []string{goodRule, swap(goodJob, `"backoffLimit":2147483647,`, "")}, 1, "gives up"},
		{"Job with a new pod an attempt", []string{goodRule, swap(goodJob, `OnFailure`, `Never`)}, 1, "gives up"},
		{"no binding Job", []string{goodRule, otherJob}, 2, "nothing was judged"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, said := judged(t, c.lines...)
			if code != c.code || !strings.Contains(said, c.says) {
				t.Fatalf("exit %d, want %d with %q; said:\n%s", code, c.code, c.says, said)
			}
		})
	}
}

func TestInputThatCannotBeRead(t *testing.T) {
	empty := t.TempDir()
	misnamed := t.TempDir()
	if err := os.WriteFile(filepath.Join(misnamed, "kit.jsonl"), []byte(goodJob+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"-render", empty}, {"-render", misnamed}, {"-render", empty, "more"}, {"-unknown"}} {
		var out, errw bytes.Buffer
		if code := run(args, &out, &errw); code != 2 || errw.Len() == 0 {
			t.Errorf("run(%q) = %d (%s), want 2 with a message", args, code, errw.String())
		}
	}
}
