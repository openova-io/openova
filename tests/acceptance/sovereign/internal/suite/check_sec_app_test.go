package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// appRepo is the checkout this test runs in: its register is the one the
// check reads on a run.
const appRepo = "../../../../.."

// The owner's password the fake store writes into the owner Secret, the
// static role's password the fake engine hands the pod (SEC-290), and the
// names the chart renders for the Application sec-g12-wp
// (platform/wordpress-tenant/chart: <application>-bp-wordpress-tenant,
// <application>-db-app-credentials).
const (
	appStoreValue = "Q7wTz0pLm3XcV9bN2sDf4GhJ6kRy8uIo"
	appStatic     = "A1a-x9Kd7Lm2Qp4Rs6Tu8Vw0"
	appRelease    = "sec-g12-wp-rtz-a"
	appFull       = "sec-g12-wp-bp-wordpress-tenant"
	appOwner      = "sec-g12-wp-db-app-credentials"
	appSPC        = appFull + "-db-password"
	appPath       = "db/static-creds/gate-sec-g12." + appFull + ".wordpress"
)

// appFake answers kubectl for check SEC-G12 and stands in for the helper of a
// test Organization.
type appFake struct {
	t        *testing.T
	pod      obj            // the WordPress pod of the release
	spc      obj            // the SecretProviderClass
	page     string         // what the PHP of the page step prints
	file     string         // the mounted file
	secrets  map[string]obj // the Secrets of the namespace: name -> data
	clusters []obj          // the CNPG Clusters of the namespace
	hrs      string         // the HelmReleases answer
	install  error          // what InstallBlueprint answers
	calls    []string       // ensure, install, remove
	removed  int
}

func appPod() obj {
	return obj{"metadata": obj{"name": "wp-0", "namespace": "gate-sec-g12", "labels": obj{"app.kubernetes.io/instance": appRelease}},
		"spec": obj{"serviceAccountName": appFull,
			"initContainers": []any{obj{"name": "wp-content-bootstrap"}},
			"containers": []any{obj{"name": "wordpress", "ports": []any{obj{"name": "http", "containerPort": 80}},
				"env":            []any{obj{"name": "WORDPRESS_DB_USER", "value": "wordpress_app"}},
				"envFrom":        []any{obj{"configMapRef": obj{"name": appFull + "-db-password-file"}}},
				"volumeMounts":   []any{obj{"name": "wp-content", "mountPath": "/var/www/html/wp-content"}, obj{"name": "db-password", "mountPath": "/var/run/secrets/openova"}},
				"readinessProbe": obj{"httpGet": obj{"path": "/", "port": "http", "httpHeaders": []any{obj{"name": "Host", "value": "wordpress.gate-sec-g12.example"}}}}}},
			"volumes": []any{obj{"name": "wp-content", "emptyDir": obj{}},
				obj{"name": "db-password", "csi": obj{"driver": "secrets-store.csi.k8s.io", "readOnly": true, "volumeAttributes": obj{"secretProviderClass": appSPC}}}}},
		"status": obj{"phase": "Running", "conditions": []any{obj{"type": "Ready", "status": "True"}}}}
}

func goodApp(t *testing.T) *appFake {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	return &appFake{t: t, pod: appPod(), page: "HTTP/1.1 200 OK\nwordpress\n", file: appStatic + "\n",
		spc: obj{"spec": obj{"provider": "openbao", "parameters": obj{"roleName": "workload", "audience": "openbao",
			"objects": "- objectName: db-password\n  secretPath: " + appPath + "\n  secretKey: password\n"}}},
		secrets: map[string]obj{
			appOwner:                       {"username": b64("wordpress"), "password": b64(appStoreValue)},
			"wordpress-oidc-client-secret": {"client-secret": b64("another-value")},
			"sh.helm.release.v1." + appRelease + ".v1": {"release": b64("H4sIAAAA")},
		},
		clusters: []obj{{"metadata": obj{"name": "sec-g12-wp-db-6e1e3f9c", "labels": obj{"app.kubernetes.io/instance": appRelease}},
			"spec": obj{"bootstrap": obj{"initdb": obj{"owner": "wordpress", "secret": obj{"name": appOwner}}}}}},
		hrs: `{"items":[{"metadata":{"name":"` + appRelease + `","namespace":"gate-sec-g12"},"spec":{}}]}`}
}

func (f *appFake) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	list := func(items ...obj) ([]byte, error) { return json.Marshal(obj{"items": items}) }
	switch {
	case line == "-n gate-sec-g12 get helmreleases.helm.toolkit.fluxcd.io -l catalyst.openova.io/app=sec-g12-wp -o json":
		return []byte(f.hrs), nil
	case line == "-n gate-sec-g12 get pods -l app.kubernetes.io/instance="+appRelease+" -o json":
		return list(f.pod, obj{"metadata": obj{"name": "secrets-birth-x"}, "spec": obj{"containers": []any{obj{"name": "birth"}}}, "status": obj{"phase": "Succeeded"}})
	case line == "-n gate-sec-g12 get secretproviderclasses.secrets-store.csi.x-k8s.io "+appSPC+" -o json":
		return json.Marshal(f.spc)
	case strings.HasPrefix(line, "-n gate-sec-g12 exec wp-0 -c wordpress -- php -r "):
		if !strings.HasSuffix(line, " -- http://127.0.0.1:80/ wordpress.gate-sec-g12.example") {
			f.t.Errorf("the page is read with %q", line)
		}
		return []byte(f.page), nil
	case line == "-n gate-sec-g12 exec wp-0 -c wordpress -- cat /var/run/secrets/openova/db-password":
		return []byte(f.file), nil
	case line == "-n gate-sec-g12 get clusters.postgresql.cnpg.io -o json":
		return list(f.clusters...)
	case line == "-n gate-sec-g12 get secrets -o json":
		items := []obj{}
		for name, data := range f.secrets {
			items = append(items, obj{"metadata": obj{"name": name}, "data": data})
		}
		return list(items...)
	}
	f.t.Fatalf("unexpected kubectl %q", line)
	return nil, nil
}

func runApp(t *testing.T, f *appFake, root string) ([]string, []string) {
	t.Helper()
	c := secAppCheck{kubectl: f.kubectl,
		ensure: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "ensure "+slug)
			return nil
		},
		install: func(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any) error {
			f.calls = append(f.calls, "install "+org+" "+bp+" "+name)
			return f.install
		},
		remove: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "remove "+slug)
			f.removed++
			return nil
		}}
	r := runCheck(t, "sec-app", c, &CheckContext{RepoRoot: root})
	names := []string{}
	for _, s := range r.run.Steps {
		names = append(names, string(s.Status)+" "+s.Name)
	}
	return failedSteps(r), names
}

func TestSecAppPasses(t *testing.T) {
	f := goodApp(t)
	failed, steps := runApp(t, f, appRepo)
	if len(failed) != 0 || len(steps) != 6 {
		t.Fatalf("%d steps (want 6), failed: %q\n%s", len(steps), failed, strings.Join(steps, "\n"))
	}
	if got := strings.Join(f.calls, ", "); got != "ensure gate-sec-g12, install gate-sec-g12 bp-wordpress-tenant sec-g12-wp, remove gate-sec-g12" {
		t.Errorf("helper calls %q", got)
	}
}

// TestSecAppEvidenceHoldsNoPassword: no step writes the owner's or the mounted password.
func TestSecAppEvidenceHoldsNoPassword(t *testing.T) {
	f := goodApp(t)
	c := secAppCheck{kubectl: f.kubectl,
		ensure:  func(context.Context, *CheckContext, string) error { return nil },
		install: func(context.Context, *CheckContext, string, string, string, map[string]any) error { return nil },
		remove:  func(context.Context, *CheckContext, string) error { return nil }}
	r := runCheck(t, "sec-app", c, &CheckContext{RepoRoot: appRepo})
	b, err := json.Marshal(r.run.Steps)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), appStoreValue) || strings.Contains(string(b), appStatic) || len(failedSteps(r)) != 0 {
		t.Errorf("the evidence holds the password or a step failed: %q", failedSteps(r))
	}
}

func TestSecAppFails(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	container := func(f *appFake) obj { return f.pod["spec"].(obj)["containers"].([]any)[0].(obj) }
	cases := []struct {
		name   string
		change func(f *appFake)
		want   string
	}{
		{"the Application never gets Ready", func(f *appFake) { f.install = errors.New("the Application sec-g12-wp in gate-sec-g12 is not Ready") },
			"is not Ready"},
		{"no HelmRelease of the Application", func(f *appFake) { f.hrs = `{"items":[]}` }, "no HelmRelease labelled catalyst.openova.io/app=sec-g12-wp"},
		{"no running WordPress pod", func(f *appFake) { f.pod["status"].(obj)["phase"] = "Pending" }, "nothing was measured"},
		{"the password comes from a secretKeyRef", func(f *appFake) {
			c := container(f)
			c["env"] = append(c["env"].([]any), obj{"name": "WORDPRESS_DB_PASSWORD", "valueFrom": obj{"secretKeyRef": obj{"name": appOwner, "key": "password"}}})
		}, "wp-0/wordpress env WORDPRESS_DB_PASSWORD <- secretKeyRef " + appOwner},
		{"an init container takes a Secret", func(f *appFake) {
			f.pod["spec"].(obj)["initContainers"].([]any)[0].(obj)["envFrom"] = []any{obj{"secretRef": obj{"name": "x"}}}
		}, "wp-0/wp-content-bootstrap envFrom secretRef x"},
		{"no CSI volume", func(f *appFake) {
			f.pod["spec"].(obj)["volumes"] = []any{obj{"name": "db-password", "secret": obj{"secretName": appOwner}}}
		}, "mounts no CSI volume of driver secrets-store.csi.k8s.io in container wordpress"},
		{"the class makes a Secret", func(f *appFake) { f.spc["spec"].(obj)["secretObjects"] = []any{obj{"secretName": "x"}} }, "sets secretObjects"},
		{"the class reads another service account's static role", func(f *appFake) {
			f.spc["spec"].(obj)["parameters"].(obj)["objects"] = "- objectName: db-password\n  secretPath: db/static-creds/gate-sec-g12.default.wordpress\n"
		}, "not db/static-creds/gate-sec-g12." + appFull + ".<database>"},
		{"the class reads the owner's mounted copy of SEC-213", func(f *appFake) {
			f.spc["spec"].(obj)["parameters"].(obj)["objects"] = "- objectName: db-password\n  secretPath: mounted/data/gate-sec-g12/sa/" + appFull + "/" + appOwner + "/e1\n"
		}, "not db/static-creds/gate-sec-g12." + appFull + ".<database>"},
		{"the class names no db-password object", func(f *appFake) {
			f.spc["spec"].(obj)["parameters"].(obj)["objects"] = "- objectName: other\n  secretPath: " + appPath + "\n"
		}, `reads object db-password at ""`},
		{"another provider", func(f *appFake) { f.spc["spec"].(obj)["provider"] = "vault" }, `provider "vault"`},
		{"the page is a database error", func(f *appFake) { f.page = "HTTP/1.1 500 Internal Server Error\nother\n" }, "not HTTP 200 with a WordPress page"},
		{"the page is not WordPress", func(f *appFake) { f.page = "HTTP/1.1 200 OK\nother\n" }, "not HTTP 200 with a WordPress page"},
		{"no pod is Ready", func(f *appFake) { f.pod["status"].(obj)["conditions"] = []any{obj{"type": "Ready", "status": "False"}} },
			"no WordPress pod of the Application is Ready"},
		{"a second Secret holds the owner's password", func(f *appFake) {
			f.secrets["sec-g12-wp-db-6e1e3f9c-app"] = obj{"password": b64(appStoreValue)}
		}, "the owner's password is in the Secrets [sec-g12-wp-db-6e1e3f9c-app " + appOwner + "]"},
		{"the owner Secret holds another user", func(f *appFake) {
			f.secrets[appOwner] = obj{"username": b64("postgres"), "password": b64(appStoreValue)}
		}, `holds username "postgres" and a password of 32 characters; want the owner wordpress`},
		{"the owner Secret holds no password", func(f *appFake) { f.secrets[appOwner] = obj{"username": b64("wordpress")} },
			"a password of 0 characters"},
		{"the owner Secret is missing", func(f *appFake) { delete(f.secrets, appOwner) }, "the owner Secret " + appOwner + " of the database operator is not in namespace gate-sec-g12"},
		{"the Cluster names no owner Secret", func(f *appFake) { f.clusters[0]["spec"] = obj{"bootstrap": obj{"initdb": obj{}}} },
			"names no owner Secret in spec.bootstrap"},
		{"no Cluster of the release", func(f *appFake) { f.clusters[0]["metadata"].(obj)["labels"] = obj{} }, "have 0 CNPG Cluster(s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := goodApp(t)
			tc.change(f)
			failed, _ := runApp(t, f, appRepo)
			if len(failed) == 0 {
				t.Fatal("the check passed")
			}
			if all := strings.Join(failed, "\n"); !strings.Contains(all, tc.want) {
				t.Errorf("no failed step says %q; failed: %q", tc.want, failed)
			}
			if f.removed != 1 {
				t.Errorf("the Organization was removed %d times, want 1", f.removed)
			}
		})
	}
}

// TestSecAppRegister: the entry is read from the register file, and a
// register without it, or with another class or removal, fails the check.
// Each case changes a line inside entry wordpress-db-owner, found by its own
// id line, so no case depends on where the entry stands in the list.
func TestSecAppRegister(t *testing.T) {
	real, err := os.ReadFile(filepath.Join(appRepo, secAppRegister))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, from, to, want string }{
		{"no entry", "  - id: wordpress-db-owner\n", "  - id: wordpress-db-gone\n", "has no entry wordpress-db-owner"},
		{"class T", "    class: U\n", "    class: T\n", `class "T"`},
		{"a name that does not match", `"^[a-z0-9]([-a-z0-9]*[a-z0-9])?-app-credentials$"`, `"^wordpress-db-app-credentials$"`, "does not match the owner Secret " + appOwner},
		{"the removal before the engine moved to SEC-291", "    removal: SEC-291\n", "    removal: SEC-290\n", `removal "SEC-290"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, ok := changeRegisterEntry(string(real), secAppEntry, tc.from, tc.to)
			if !ok {
				t.Fatalf("entry %s of the register holds no %q to change", secAppEntry, tc.from)
			}
			failed, _ := runApp(t, goodApp(t), appRegisterRoot(t, text))
			if all := strings.Join(failed, "\n"); !strings.Contains(all, tc.want) {
				t.Errorf("no failed step says %q; failed: %q", tc.want, failed)
			}
		})
	}
}

// TestSecAppRegisterEntryAnywhere: the change of the removal finds entry
// wordpress-db-owner and changes it inside that entry both when the entry is
// the last of the list and when another entry follows it; the same line of
// the entries around it stays as it is.
func TestSecAppRegisterEntryAnywhere(t *testing.T) {
	head := "schema: openova.io/secret-object-register/v1\nallowedUnmatched: 432\nentries:\n"
	other := func(id string) string {
		return "  - id: " + id + "\n    namespace: velero\n    name: \"^" + id + "$\"\n    class: U\n    consumer: \"a pod\"\n    reason: \"an upstream chart\"\n    removal: SEC-291\n    reviewBy: \"2027-11-01\"\n"
	}
	owner := func(removal string) string {
		return "  - id: wordpress-db-owner\n    namespace: \"<organization>\"\n    name: \"^[a-z0-9]([-a-z0-9]*[a-z0-9])?-app-credentials$\"\n    class: U\n    consumer: \"spec.bootstrap.initdb.secret\"\n    reason: \"the database operator\"\n    removal: " + removal + "\n    reviewBy: \"2027-11-01\"\n"
	}
	tail := "metadataAccess: []\n"
	for _, tc := range []struct {
		name     string
		register func(removal string) string
	}{
		{"the entry is the last", func(r string) string { return head + other("before") + owner(r) + tail }},
		{"an entry follows the entry", func(r string) string { return head + other("before") + owner(r) + other("after") + tail }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := changeRegisterEntry(tc.register("SEC-291"), secAppEntry, "    removal: SEC-291\n", "    removal: SEC-290\n")
			if !ok {
				t.Fatal("entry wordpress-db-owner holds no removal SEC-291 to change")
			}
			if want := tc.register("SEC-290"); got != want {
				t.Fatalf("the changed register is\n%s\nwant\n%s", got, want)
			}
			if _, ok := changeRegisterEntry(tc.register("SEC-291"), secAppEntry, "    namespace: velero\n", "    namespace: x\n"); ok {
				t.Error("a line of another entry was changed as a line of entry wordpress-db-owner")
			}
			if failed, _ := runApp(t, goodApp(t), appRegisterRoot(t, tc.register("SEC-291"))); len(failed) != 0 {
				t.Errorf("the unchanged register fails the check: %q", failed)
			}
			failed, _ := runApp(t, goodApp(t), appRegisterRoot(t, got))
			if all := strings.Join(failed, "\n"); !strings.Contains(all, `removal "SEC-290"`) {
				t.Errorf(`no failed step says removal "SEC-290"; failed: %q`, failed)
			}
		})
	}
}

// changeRegisterEntry replaces from with to, once, inside entry id of the
// register text: from the entry's "  - id: <id>" line to the next "  - id: "
// line or the next top-level key, whichever comes first, wherever the entry
// stands in the list. It answers false when the register has no entry id or
// the entry holds no from.
func changeRegisterEntry(text, id, from, to string) (string, bool) {
	head := "  - id: " + id + "\n"
	start := strings.Index("\n"+text, "\n"+head)
	if start < 0 {
		return "", false
	}
	end := len(text)
	for i := start + len(head); i < len(text); {
		line, _, _ := strings.Cut(text[i:], "\n")
		if strings.HasPrefix(line, "  - id: ") || (line != "" && line[0] != ' ' && line[0] != '#') {
			end = i
			break
		}
		i += len(line) + 1
	}
	block := text[start:end]
	if !strings.Contains(block, from) {
		return "", false
	}
	return text[:start] + strings.Replace(block, from, to, 1) + text[end:], true
}

// appRegisterRoot writes text as the register of a new checkout and answers
// the checkout's root.
func appRegisterRoot(t *testing.T, text string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, filepath.FromSlash(secAppRegister))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestSecAppObjectPath(t *testing.T) {
	for objects, want := range map[string]string{
		"- objectName: db-password\n  secretPath: a/b\n  secretKey: password\n":                      "a/b",
		"- objectName: other\n  secretPath: x\n- objectName: \"db-password\"\n  secretPath: 'y/z'\n": "y/z",
		"- secretPath: q\n  objectName: db-password\n":                                               "q",
		"- objectName: other\n  secretPath: x\n":                                                     "",
		"":                                                                                           "",
	} {
		if got := secAppObjectPath(objects, "db-password"); got != want {
			t.Errorf("secAppObjectPath(%q) = %q, want %q", objects, got, want)
		}
	}
}

func TestSecAppNeedsRegionAndRepo(t *testing.T) {
	c := secAppCheck{}
	if err := c.Run(context.Background(), &CheckContext{RepoRoot: "x"}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
	if err := c.Run(context.Background(), &CheckContext{Regions: []kube.Region{{ID: "a"}}}, nil); err == nil || !strings.Contains(err.Error(), "no --repo-root") {
		t.Errorf("no repo root: %v", err)
	}
}

func TestSecAppRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() == secAppID {
			return
		}
	}
	t.Fatal("SEC-G12 is not registered")
}
