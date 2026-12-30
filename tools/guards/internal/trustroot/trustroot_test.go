package trustroot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// fake answers kubectl and node commands from a table keyed by the argv after the
// kubeconfig flags; a key missing from the table fails the command.
type fake struct {
	out   map[string]string
	fail  map[string]bool
	calls []string
}

func (f *fake) run(stdin io.Reader, stdout io.Writer, argv ...string) error {
	key := strings.Join(argv, " ")
	for _, p := range []string{"kubectl --kubeconfig kc --context c1 ", "kubectl --kubeconfig kc "} {
		key = strings.TrimPrefix(key, p)
	}
	f.calls = append(f.calls, key)
	o, ok := f.out[key]
	if !ok {
		return fmt.Errorf("unexpected command %q", key)
	}
	if _, err := io.WriteString(stdout, o); err != nil {
		return err
	}
	if f.fail[key] {
		return errors.New("exit status 2")
	}
	return nil
}

func nodesJSON(annotations ...string) string {
	var items []string
	for i, a := range annotations {
		ann := ""
		if a != "" {
			ann = fmt.Sprintf(`"annotations":{%q:%q},`, EncryptHashAnnotation, a)
		}
		items = append(items, fmt.Sprintf(`{"metadata":{%s"name":"s%d"},"status":{"conditions":[{"type":"Ready","status":"True"}],"nodeInfo":{"kubeletVersion":"v1.33.13+k3s2"}}}`, ann, i))
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func statusJSON(typ string, sealed bool, version string) string {
	return fmt.Sprintf(`{"type":%q,"initialized":true,"sealed":%t,"version":%q,"migration":false}`, typ, sealed, version)
}

func healthy() *fake {
	f := &fake{out: map[string]string{
		"get nodes -l " + ControlPlaneLabel + " -o json":                  nodesJSON("reencrypt_finished-abc", "reencrypt_finished-abc"),
		"-n openbao get statefulset openbao -o jsonpath={.spec.replicas}": "1",
		"-n openbao exec openbao-0 -c openbao -- bao status -format=json": statusJSON("static", false, "2.7.2"),
		"nx s0 k3s secrets-encrypt status":                                "Encryption Status: Enabled\nCurrent Rotation Stage: reencrypt_finished\nServer Encryption Hashes: All hashes match\n",
		"nx s1 k3s secrets-encrypt status":                                "Encryption Status: Enabled\nCurrent Rotation Stage: start\nServer Encryption Hashes: All hashes match\n",
	}, fail: map[string]bool{}}
	for _, s := range RemovedSecrets {
		f.out["-n openbao get secret "+s+" --ignore-not-found -o name"] = ""
	}
	return f
}

func failures(res []Result) []string {
	var out []string
	for _, r := range res {
		if r.Err != nil {
			out = append(out, r.Name+": "+r.Err.Error())
		}
	}
	return out
}

func TestCheckPassesOnAMigratedCluster(t *testing.T) {
	f := healthy()
	k := Kube{Run: f.run, Kubectl: "kubectl", Kubeconfig: "kc", Context: "c1"}
	res := Check(k, "openbao", NodeFlag(f.run, "nx", false))
	if fl := failures(res); len(fl) > 0 {
		t.Fatalf("failures on a migrated cluster: %v", fl)
	}
	want := []string{
		"etcd encryption (node annotations)",
		"etcd encryption status on s0",
		"etcd encryption status on s1",
		"unseal-key and root-token secrets absent",
		"openbao seal and version on openbao-0",
	}
	var got []string
	for _, r := range res {
		got = append(got, r.Name)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("checks run = %q, want %q", got, want)
	}
}

func TestCheckFailsOnEachUnmigratedState(t *testing.T) {
	cases := map[string]func(f *fake){
		"no annotation": func(f *fake) {
			f.out["get nodes -l "+ControlPlaneLabel+" -o json"] = nodesJSON("reencrypt_finished-abc", "")
		},
		"rotation in progress": func(f *fake) {
			f.out["get nodes -l "+ControlPlaneLabel+" -o json"] = nodesJSON("reencrypt_active-abc", "reencrypt_active-abc")
		},
		"hashes differ": func(f *fake) {
			f.out["get nodes -l "+ControlPlaneLabel+" -o json"] = nodesJSON("start-abc", "start-abd")
		},
		"no server":    func(f *fake) { f.out["get nodes -l "+ControlPlaneLabel+" -o json"] = `{"items":[]}` },
		"nodes unread": func(f *fake) { delete(f.out, "get nodes -l "+ControlPlaneLabel+" -o json") },
		"status disabled": func(f *fake) {
			f.out["nx s1 k3s secrets-encrypt status"] = "Encryption Status: Disabled\nCurrent Rotation Stage: start\nServer Encryption Hashes: All hashes match\n"
		},
		"status mismatch": func(f *fake) {
			f.out["nx s0 k3s secrets-encrypt status"] = "Encryption Status: Enabled\nCurrent Rotation Stage: start\nServer Encryption Hashes: hash does not match between s0 and s1\n"
		},
		"status unreadable": func(f *fake) { f.out["nx s0 k3s secrets-encrypt status"] = "no such command\n" },
		"unseal secret present": func(f *fake) {
			f.out["-n openbao get secret openbao-unseal-keys --ignore-not-found -o name"] = "secret/openbao-unseal-keys\n"
		},
		"root token secret present": func(f *fake) {
			f.out["-n openbao get secret openbao-root-token --ignore-not-found -o name"] = "secret/openbao-root-token\n"
		},
		"secret unreadable": func(f *fake) {
			delete(f.out, "-n openbao get secret openbao-recovery-seed --ignore-not-found -o name")
		},
		"shamir seal": func(f *fake) {
			f.out["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = statusJSON("shamir", false, "2.7.2")
		},
		"old version": func(f *fake) {
			f.out["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = statusJSON("static", false, "2.3.1")
		},
		"sealed": func(f *fake) {
			f.out["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = statusJSON("static", true, "2.7.2")
			f.fail["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = true
		},
		"status not json": func(f *fake) {
			f.out["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = "error"
			f.fail["-n openbao exec openbao-0 -c openbao -- bao status -format=json"] = true
		},
		"no replicas":   func(f *fake) { f.out["-n openbao get statefulset openbao -o jsonpath={.spec.replicas}"] = "" },
		"second member": func(f *fake) { f.out["-n openbao get statefulset openbao -o jsonpath={.spec.replicas}"] = "2" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := healthy()
			mutate(f)
			k := Kube{Run: f.run, Kubectl: "kubectl", Kubeconfig: "kc", Context: "c1"}
			if fl := failures(Check(k, "openbao", &Node{Run: f.run, Command: []string{"nx"}})); len(fl) == 0 {
				t.Fatalf("no failure for %s; calls %v", name, f.calls)
			}
		})
	}
}

func TestMigratedRules(t *testing.T) {
	ok := BaoStatus{Type: "static", Initialized: true, Version: "2.7.2"}
	if err := ok.Migrated(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]BaoStatus{
		"empty type":    {Initialized: true, Version: "2.7.2"},
		"uninitialised": {Type: "static", Version: "2.7.2"},
		"migration":     {Type: "static", Initialized: true, Version: "2.7.2", Migration: true},
		"2.70":          {Type: "static", Initialized: true, Version: "2.70.0"},
	} {
		if s.Migrated() == nil {
			t.Errorf("%s passed", name)
		}
	}
}

func TestParseBaoStatusReadsOutputOfAFailedRun(t *testing.T) {
	s, err := ParseBaoStatus([]byte(statusJSON("static", true, "2.7.2")), errors.New("exit status 2"))
	if err != nil || !s.Sealed {
		t.Fatalf("got %+v %v", s, err)
	}
	if _, err := ParseBaoStatus(nil, nil); err == nil {
		t.Fatal("empty output passed")
	}
}

func TestExecRunnerKeepsStdoutAndNamesStderr(t *testing.T) {
	var b bytes.Buffer
	if err := Exec(strings.NewReader("in"), &b, "cat"); err != nil || b.String() != "in" {
		t.Fatalf("cat: %q %v", b.String(), err)
	}
	err := Exec(nil, &b, "sh", "-c", "echo boom >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("got %v", err)
	}
	if Exec(nil, &b) == nil {
		t.Fatal("empty argv passed")
	}
}

func TestNodeQuotesArgvIntoOneShellWordForSsh(t *testing.T) {
	argv := []string{"sh", "-c", `echo "$1" it's`, "sh", "a b"}
	q := ShellQuote(argv)
	var b bytes.Buffer
	if err := Exec(nil, &b, "sh", "-c", `eval "set -- $1"; for a in "$@"; do printf '[%s]' "$a"; done`, "sh", q); err != nil {
		t.Fatal(err)
	}
	if b.String() != `[sh][-c][echo "$1" it's][sh][a b]` {
		t.Fatalf("round trip %q", b.String())
	}
	var got [][]string
	run := func(_ io.Reader, _ io.Writer, a ...string) error {
		got = append(got, a)
		return nil
	}
	if NodeFlag(run, "  ", true) != nil {
		t.Fatal("empty flag gave a node")
	}
	n := NodeFlag(run, "ssh -l root", true)
	if _, err := n.Out("s0", nil, "k3s", "x y"); err != nil {
		t.Fatal(err)
	}
	n.Quote = false
	if _, err := n.Out("s0", nil, "k3s", "x y"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%q", got) != `[["ssh" "-l" "root" "s0" "'k3s' 'x y'"] ["ssh" "-l" "root" "s0" "k3s" "x y"]]` {
		t.Fatalf("argv %q", got)
	}
}
