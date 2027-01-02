package main

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// Nobody in the tree opens the bus without an account, and the search sees the ones that do.
func TestEveryClientOfTheTreeSignsIn(t *testing.T) {
	wrong, found, err := clients(os.DirFS("../../../.."), noClients)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wrong {
		t.Error(w)
	}
	t.Logf("found %v", found)
	// The services' library, the controllers', catalyst-api's readers, the relay and the
	// metering; the two checks of the gate and the bus's own test; a Pod of each service.
	for kind, least := range map[string]int{"Go": 10, "tool": 3, "Pod": 15} {
		if found[kind] < least {
			t.Errorf("found %d clients of the kind %s, want %d: the search has gone blind", found[kind], kind, least)
		}
	}
}

const (
	goHead    = "package p\n\nimport \"github.com/nats-io/nats.go\"\n\n"
	goShared  = "package p\n\nimport (\n\t\"github.com/nats-io/nats.go\"\n\t\"github.com/openova-io/openova/core/controllers/pkg/natsbus\"\n)\n\n"
	deploy    = "kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: x\n          env:\n"
	toolLogin = "export NATS_PASSWORD=\"$(cat \"$NATS_SIGNIN_FILE\")\"\n"
)

// A client that nobody wrote into a list is found by what it does, each for its own reason.
func TestANewClientWithoutAnAccountIsFound(t *testing.T) {
	for _, c := range []struct{ name, file, text, want string }{
		{"a Go file outside the services' folders", "tests/acceptance/new.go", goHead + "func fresh() { _, _ = nats.Connect(\"nats://x:4222\") }\n", "opens the bus in fresh and does not sign in"},
		{"a Go file in a new folder at the root", "fresh/new.go", goHead + "func fresh() { _, _ = nats.Connect(\"nats://x:4222\") }\n", "opens the bus in fresh and does not sign in"},
		{"the options' own Connect", "core/services/domain/new.go", goHead + "func fresh() { o := nats.GetDefaultOptions(); o.Url = \"x\"; _, _ = o.Connect() }\n", "opens the bus in fresh and does not sign in"},
		{"options written out", "core/services/domain/new.go", goHead + "func fresh() { _, _ = nats.Options{Url: \"x\"}.Connect() }\n", "opens the bus in fresh and does not sign in"},
		{"options kept in a variable", "core/services/domain/new.go", goHead + "var given nats.Options\n\nfunc fresh() { _, _ = given.Connect() }\n", "opens the bus in a declaration and does not sign in"},
		{"the call taken as a value", "core/services/domain/new.go", goHead + "var dial = nats.Connect\n\nfunc fresh() { _, _ = dial(\"x\") }\n", "opens the bus in a declaration and does not sign in"},
		{"a helper that takes the options of its caller", "core/pkg/helper.go", goHead + "func Dial(url string, o ...nats.Option) (*nats.Conn, error) { return nats.Connect(url, o...) }\n", "opens the bus in Dial and does not sign in"},
		{"the library under another name", "core/services/domain/new.go", strings.Replace(goHead, "\"github", "bus \"github", 1) + "func fresh() { _, _ = bus.Connect(\"x\") }\n", "opens the bus in fresh and does not sign in"},
		{"two connections and one sign-in", "core/services/domain/new.go", goShared + "func fresh() { _, _ = nats.Connect(\"x\", natsbus.SignIn()...); _, _ = nats.Connect(\"y\") }\n", "opens the bus in fresh and does not sign in"},
		{"a signIn that reads no password", "core/services/domain/new.go", goHead + "func signIn() []nats.Option { return nil }\n\nfunc fresh() { _, _ = nats.Connect(\"x\", signIn()...) }\n", "with a signIn that does not read NATS_SIGNIN_FILE"},
		{"a library around the bus", "core/services/domain/new.go", "package p\n\nimport \"github.com/nats-io/jsm.go/natscontext\"\n\nfunc fresh() { _, _ = natscontext.Connect(\"x\") }\n", "opens the bus in its import of github.com/nats-io/jsm.go/natscontext"},
		{"a test that reads the platform's bus", "tests/e2e/new_test.go", goHead + "func fresh() { _, _ = nats.Connect(\"nats://nats-jetstream.nats-system.svc:4222\") }\n", "opens the bus in fresh and does not sign in"},
		{"a script in the toolbox, by deployments/", "tests/new.sh", "#!/bin/sh\nkubectl -n nats-system exec deployments/nats-jetstream-box -- ls\n", "names the toolbox of the bus (nats-jetstream-box)"},
		{"a script that looks for the toolbox's Pod", "scripts/new.sh", "#!/bin/sh\nkubectl get pod -l app.kubernetes.io/component=nats-box\n", "names the toolbox of the bus (nats-box)"},
		{"a script that reads the password and listens on the common inbox", "tests/new.sh", toolLogin + "kubectl exec deploy/nats-jetstream-box -- ls\n", "names the toolbox of the bus (nats-jetstream-box)"},
		{"the tool in a script", "tools/new.sh", "#!/bin/sh\nnats -s nats://127.0.0.1:4222 stream get CATALYST_ORG 1\n", "runs the tool of the bus"},
		{"the tool in a program's list of words", "tools/new.ts", "spawn('nats',\n  'stream', 'get')\n", "runs the tool of the bus"},
		{"the tool in a container's list, one word to a line", "clusters/new.yaml", "command:\n  - nats\n  - stream\n", "runs the tool of the bus"},
		{"the tool in a page's block of commands", "platform/x/README.md", "Look:\n\n```bash\nnats stream ls\n```\n", "runs the tool of the bus"},
		{"a port-forward", "tools/new.sh", "#!/bin/sh\nkubectl -n nats-system port-forward \\\n  svc/nats-jetstream 4222:4222 &\n./read-orders 127.0.0.1\n", "forwards a port to the bus and has no account"},
		{"a port-forward by a name kept elsewhere", "tools/new.sh", "#!/bin/sh\nS=nats-jetstream\nkubectl port-forward \"svc/$S\" 9000:client &\n", "forwards a port to the bus and has no account"},
		{"a page's script", "products/x/ui/new.ts", "import { connect } from 'nats.ws'\n", "loads a library of the bus and does not sign in"},
		{"a Python program", "products/x/new.py", "import nats\n", "loads a library of the bus and does not sign in"},
		{"a workload of a chart", "products/chargeback/chart/templates/new.yaml", deploy + "            - {name: NATS_URL, value: \"nats://nats-jetstream.nats-system.svc.cluster.local:4222\"}\n", "holds a Pod that speaks of the bus and mounts no password"},
		{"a workload that no installation runs yet", "products/x/chart/templates/new.yaml", "{{- if .Values.fresh.enabled }}\n" + deploy + "            - {name: URL, value: {{ .Values.fresh.natsURL }}}\n{{- end }}\n", "holds a Pod that speaks of the bus and mounts no password"},
		{"a workload of a manifest", "clusters/new/job.yaml", strings.Replace(deploy, "containers", "initContainers", 1) + "            - {name: NATS_URL, value: x}\n", "holds a Pod that speaks of the bus and mounts no password"},
	} {
		wrong, _, err := clients(fstest.MapFS{c.file: {Data: []byte(c.text)}}, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(wrong) != 1 || !strings.HasPrefix(wrong[0], c.file+" ") || !strings.Contains(wrong[0], c.want) {
			t.Errorf("%s: %q, want one finding with %q", c.name, wrong, c.want)
		}
	}
	// The library without a name cannot be read, so it is refused whole.
	if _, _, err := clients(fstest.MapFS{"x.go": {Data: []byte(strings.Replace(goHead, "\"github", ". \"github", 1))}}, nil); err == nil {
		t.Error("an import of the library without a name passes")
	}
}

func TestAClientWithAnAccountPasses(t *testing.T) {
	own := "import (\n\t\"os\"\n\n\t\"github.com/nats-io/nats.go\"\n)\n\nfunc signIn() []nats.Option {\n\treturn []nats.Option{func(o *nats.Options) error { o.User = os.Getenv(\"NATS_SIGNIN_FILE\"); return nil }}\n}\n"
	for name, tree := range map[string]map[string]string{
		"the shared sign-in":       {"a/a.go": goShared + "func f() { _, _ = nats.Connect(\"x\", natsbus.SignIn()...) }\n"},
		"a package's own":          {"a/a.go": goHead + "func f() { _, _ = nats.Connect(\"x\", signIn()...) }\n", "a/signin.go": "package p\n\n" + own},
		"a test's own server":      {"a/a_test.go": goHead + "func f(url string) { _, _ = nats.Connect(url) }\n"},
		"the toolbox":              {"a.sh": toolLogin + "kubectl exec deploy/nats-jetstream-box -- nats --inbox-prefix \"_INBOX_$NATS_USER\" stream ls\n"},
		"a workload with its way":  {"a.yaml": deploy + "            {{- include \"openova.bus.env\" (dict \"account\" \"billing\") | nindent 12 }}\n            - {name: NATS_URL, value: x}\n"},
		"a word in a comment":      {"a.sh": "# nats stream get, in nats-jetstream-box\necho NATS\n", "b.yaml": deploy + "            # as NATS does\n", "c.tpl": "{{- /*\nthe nats-jetstream-box\n*/ -}}\n"},
		"a text for people":        {"docs/a.md": "kubectl exec deploy/nats-jetstream-box -- nats stream ls\n", "a/README.md": "The nats-box has a version of its own.\n"},
		"a forward to another one": {"a.sh": "kubectl port-forward svc/web 8080 # the audit goes to NATS\n"},
	} {
		files := fstest.MapFS{}
		for p, text := range tree {
			files[p] = &fstest.MapFile{Data: []byte(text)}
		}
		if wrong, _, err := clients(files, nil); err != nil || len(wrong) != 0 {
			t.Errorf("%s: %q, %v", name, wrong, err)
		}
	}
}

// A file that is named as no client stays named only while it looks like one, and
// only for the kind it is named for.
func TestAnEntryThatGrewOldIsFound(t *testing.T) {
	tree := fstest.MapFS{"a.sh": {Data: []byte("nats stream ls\n")}, "b.sh": {Data: []byte("ls\n")}}
	wrong, _, err := clients(tree, map[string]string{"a.sh: tool": "a server of its own", "b.sh: tool": "the same", "gone.sh: Pod": "the same"})
	if err != nil || len(wrong) != 2 || !strings.HasPrefix(wrong[0], "b.sh: tool is named") || !strings.HasPrefix(wrong[1], "gone.sh: Pod is named") {
		t.Errorf("%q, %v", wrong, err)
	}
	wrong, _, err = clients(fstest.MapFS{"a.sh": {Data: []byte("nats stream ls\n")}}, map[string]string{"a.sh: Go": "another kind"})
	if err != nil || len(wrong) != 2 {
		t.Errorf("an entry of another kind covers the file: %q, %v", wrong, err)
	}
}
