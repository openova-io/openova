package kubeconfigrules_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules/kubeconfigrulestest"
)

const ownServer = "https://10.96.0.1:443"

// document is a kubeconfig whose current context uses "a"; extra lines go into
// the user or the cluster of the entries named "b", which no context selects.
func document(server, user, cluster string) []byte {
	return []byte(`apiVersion: v1
kind: Config
clusters:
- name: a
  cluster:
    server: ` + server + `
- name: b
  cluster:
    server: ` + server + `
` + cluster + `
contexts:
- name: a
  context: {cluster: a, user: a}
current-context: a
users:
- name: a
  user: {token: inline-a}
- name: b
  user:
    token: inline-b
` + user + `
`)
}

func TestInlineDocumentPasses(t *testing.T) {
	doc := document("https://203.0.113.5:6443", "    username: u", "    insecure-skip-tls-verify: true")
	if err := kubeconfigrules.Check(doc); err != nil {
		t.Fatalf("Check: %v", err)
	}
	cfg, err := kubeconfigrules.RESTConfig(doc)
	if err != nil {
		t.Fatalf("RESTConfig: %v", err)
	}
	if cfg.Host != "https://203.0.113.5:6443" || cfg.BearerToken != "inline-a" {
		t.Fatalf("client configuration = host %q", cfg.Host)
	}
}

// Every refused field sits in an entry no context selects: the whole document
// is read, not only what the current context reaches.
func TestDocumentThatNamesAProgramOrAFileIsRefused(t *testing.T) {
	const place = "/some/where/private"
	for _, c := range []struct{ field, user, cluster string }{
		{field: "user.exec", user: "    exec: {apiVersion: client.authentication.k8s.io/v1, command: " + place + ", interactiveMode: Never}"},
		{field: "user.auth-provider", user: "    auth-provider: {name: oidc, config: {idp-certificate-authority: " + place + "}}"},
		{field: "user.tokenFile", user: "    tokenFile: " + place},
		{field: "user.client-certificate", user: "    client-certificate: " + place},
		{field: "user.client-key", user: "    client-key: " + place},
		{field: "cluster.certificate-authority", cluster: "    certificate-authority: " + place},
	} {
		t.Run(c.field, func(t *testing.T) {
			doc := document("https://203.0.113.5:6443", c.user, c.cluster)
			_, loadErr := kubeconfigrules.Load(doc)
			_, restErr := kubeconfigrules.RESTConfig(doc)
			for name, err := range map[string]error{"Check": kubeconfigrules.Check(doc), "Load": loadErr, "RESTConfig": restErr} {
				if !errors.Is(err, kubeconfigrules.ErrRefused) {
					t.Errorf("%s: error = %v, want ErrRefused", name, err)
					continue
				}
				if !strings.Contains(err.Error(), c.field) || strings.Contains(err.Error(), place) {
					t.Errorf("%s: %q must name the field and not its value", name, err)
				}
			}
		})
	}
}

func TestDocumentThatDoesNotParseIsRefused(t *testing.T) {
	for _, doc := range []string{"", "  \n", "clusters: [", "clusters: private-word"} {
		err := kubeconfigrules.Check([]byte(doc))
		if !errors.Is(err, kubeconfigrules.ErrRefused) {
			t.Errorf("Check(%q) = %v, want ErrRefused", doc, err)
			continue
		}
		if strings.Contains(err.Error(), "private-word") {
			t.Errorf("the refusal quotes the document: %v", err)
		}
	}
}

// The API's own document for the cluster it runs in names the Pod's projected
// token. A loader takes it; an entrance does not, and neither does a loader
// when one cluster entry of the document is another server or another file is named.
func TestOwnClusterDocumentIsForLoadersOnly(t *testing.T) {
	dir := t.TempDir()
	own, other := filepath.Join(dir, "token"), filepath.Join(dir, "other")
	for _, f := range []string{own, other} {
		if err := os.WriteFile(f, []byte("projected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kubeconfigrulestest.OwnCluster(t, ownServer, own)
	doc := document(ownServer, "    tokenFile: "+own, "")
	if _, err := kubeconfigrules.RESTConfig(doc); err != nil {
		t.Errorf("RESTConfig of the own-cluster document: %v", err)
	}
	if err := kubeconfigrules.Check(doc); !errors.Is(err, kubeconfigrules.ErrRefused) {
		t.Errorf("Check of the own-cluster document = %v, want ErrRefused", err)
	}
	for name, doc := range map[string][]byte{
		"another file":       document(ownServer, "    tokenFile: "+other, ""),
		"another server":     document("https://203.0.113.5:6443", "    tokenFile: "+own, ""),
		"one server differs": []byte(strings.Replace(string(document(ownServer, "    tokenFile: "+own, "")), ownServer, "https://203.0.113.5:6443", 1)),
		"through a proxy":    document(ownServer, "    tokenFile: "+own, "    proxy-url: http://203.0.113.5:3128"),
		"and a program":      document(ownServer, "    tokenFile: "+own+"\n    exec: {apiVersion: client.authentication.k8s.io/v1, command: x, interactiveMode: Never}", ""),
	} {
		if _, err := kubeconfigrules.RESTConfig(doc); !errors.Is(err, kubeconfigrules.ErrRefused) {
			t.Errorf("%s: error = %v, want ErrRefused", name, err)
		}
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := kubeconfigrules.RESTConfig(doc); !errors.Is(err, kubeconfigrules.ErrRefused) {
		t.Errorf("outside a cluster: error = %v, want ErrRefused", err)
	}
}
