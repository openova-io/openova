package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The names the chart renders for the Application sec-g13-wp
// (platform/wordpress-tenant/chart), and the values of the fake engine.
const (
	dbRelease    = "sec-g13-wp-rtz-a"
	dbFull       = "sec-g13-wp-bp-wordpress-tenant"
	dbCluster    = "sec-g13-wp-db-6e1e3f9c"
	dbPrimary    = dbCluster + "-1"
	dbOwnerSec   = "sec-g13-wp-db-app-credentials"
	dbStatic     = "gate-sec-g13." + dbFull + ".wordpress"
	dbBinder     = "sec-g13-wp-rtz-a-openbao-db-binder"
	dbStatic1    = "Sx1-a8Bc0De2Fg4Hi6Jk8Lm"
	dbStatic2    = "Sx2-z7Yx5Wv3Ut1Sr9Qp7On"
	dbOwnerValue = "Q7wTz0pLm3XcV9bN2sDf4GhJ6kRy8uIo"
	dbDynUser    = "v-kube-sec-g13-r-ro-AbCdEf"
	dbDynValue   = "Dy1-n4Mi5cPa6sSw7oRd8"
	dbTable      = "wp_commentmeta"
)

// dbFake answers kubectl for check SEC-G13: the cluster, the primary instance
// running secDBPsqlScript and an OpenBao server pod. secDBBaoScript itself runs,
// against the bao of dbFakeBao; the fake store drops the dynamic user when the
// token that read it is revoked, as OpenBao does.
type dbFake struct {
	t          *testing.T
	pod        obj            // the WordPress pod of the release
	spc        obj            // its SecretProviderClass
	clusters   []obj          // the CNPG Clusters of the namespace
	secrets    map[string]obj // name -> data
	jobs       []string       // the service accounts of the binder Jobs
	primaries  string         // the primary pods the API lists
	staticOK   bool           // the mounted password opens a session
	current    string         // the role a static session takes
	readerRead string         // what the reader's read of db/creds gives
	otherRead  string         // what the other's read gives
	mgmt       string         // rolsuper/has_table_privilege of the management role
	mgmtRead   string         // a read as the management role
	goneAfter  int            // polls of pg_roles that still list the dynamic user
	rotate     string         // what the rotation gives
	changeAt   int            // reads of the file after the rotation before it changes; -1 never
	oldWorks   bool           // the old password still opens a session after the rotation
	loginRoles []string       // pg_roles with rolcanlogin
	logins     int            // logins the fake reports tried, -1 all
	rotated    bool
	reads      int
	polls      int
	dropped    bool     // the dynamic user went with the token that read it
	revoked    []string // the operations whose token was revoked
	calls      []string
	removed    int
	values     map[string]any // what InstallBlueprint got
}

func goodDB(t *testing.T) *dbFake {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	return &dbFake{t: t, primaries: dbPrimary, staticOK: true, current: "wordpress", readerRead: "ok", otherRead: "denied",
		mgmt: "false/false", mgmtRead: "denied", goneAfter: 2, rotate: "ok", changeAt: 1, logins: -1,
		loginRoles: []string{"openbao_dbadmin", "postgres", "streaming_replica", "wordpress_app"},
		pod: obj{"metadata": obj{"name": "wp-0", "namespace": secDBOrg, "labels": obj{"app.kubernetes.io/instance": dbRelease}},
			"spec": obj{"serviceAccountName": dbFull,
				"containers": []any{obj{"name": "wordpress",
					"env":          []any{obj{"name": "WORDPRESS_DB_USER", "value": "wordpress_app"}},
					"volumeMounts": []any{obj{"name": "db-password", "mountPath": "/var/run/secrets/openova"}}}},
				"volumes": []any{obj{"name": "db-password", "csi": obj{"driver": "secrets-store.csi.k8s.io", "volumeAttributes": obj{"secretProviderClass": dbFull + "-db-password"}}}}},
			"status": obj{"phase": "Running", "conditions": []any{obj{"type": "Ready", "status": "True"}}}},
		spc: obj{"spec": obj{"provider": "openbao", "parameters": obj{"roleName": "workload",
			"objects": "- objectName: db-password\n  secretPath: db/static-creds/" + dbStatic + "\n  secretKey: password\n"}}},
		clusters: []obj{{"metadata": obj{"name": dbCluster, "labels": obj{"app.kubernetes.io/instance": dbRelease}},
			"spec": obj{"bootstrap": obj{"initdb": obj{"owner": "wordpress", "database": "wordpress", "secret": obj{"name": dbOwnerSec}}}}}},
		secrets: map[string]obj{
			dbOwnerSec:                     {"username": b64("wordpress"), "password": b64(dbOwnerValue)},
			"wordpress-oidc-client-secret": {"client-secret": b64("another-value")},
			dbCluster + "-ca":              {"ca.crt": b64("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")},
		},
		jobs: []string{dbBinder}}
}

// dbAssigns reads the shell assignments in front of a script: name=value or
// name='quoted value' (shellQuote), one per line.
func dbAssigns(script, body string) map[string]string {
	head, _, _ := strings.Cut(script, body)
	out := map[string]string{}
	for head != "" {
		name, rest, ok := strings.Cut(head, "=")
		if !ok {
			break
		}
		v := ""
		if strings.HasPrefix(rest, "'") {
			rest = rest[1:]
			for {
				i := strings.Index(rest, "'")
				if i < 0 {
					rest = ""
					break
				}
				v += rest[:i]
				rest = rest[i+1:]
				if !strings.HasPrefix(rest, `\''`) {
					break
				}
				v += "'"
				rest = rest[3:]
			}
			_, rest, _ = strings.Cut(rest, "\n")
		} else {
			v, rest, _ = strings.Cut(rest, "\n")
		}
		out[name] = v
		head = rest
	}
	return out
}

func (f *dbFake) file() string {
	if f.rotated {
		f.reads++
		if f.changeAt >= 0 && f.reads > f.changeAt {
			return dbStatic2
		}
	}
	return dbStatic1
}

func (f *dbFake) psql(a map[string]string) string {
	switch a["op"] {
	case "login":
		pass := dbStatic1
		if f.rotated && f.reads > f.changeAt && f.changeAt >= 0 {
			pass = dbStatic2
		}
		switch {
		case a["user"] == "wordpress_app" && f.staticOK && (a["pass"] == pass || (f.oldWorks && a["pass"] == dbStatic1)):
			return "login=ok\nanswer=wordpress_app/" + f.current + "\n"
		case a["user"] == dbDynUser && a["pass"] == dbDynValue && !f.dropped:
			if a["sql"] != "SELECT session_user || '/' || current_user || '/' || (SELECT count(*) FROM public."+dbTable+")" {
				f.t.Errorf("the dynamic user runs %q", a["sql"])
			}
			return "login=ok\nanswer=" + dbDynUser + "/wordpress_ro/42\n"
		}
		return "login=refused\n"
	case "super":
		switch {
		case strings.HasPrefix(a["sql"], "SELECT tablename FROM pg_catalog.pg_tables"):
			return "result=ok\nanswer=" + dbTable + "\n"
		case strings.HasPrefix(a["sql"], "SELECT rolsuper::text"):
			if a["sql"] != "SELECT rolsuper::text || '/' || pg_catalog.has_table_privilege('openbao_dbadmin', 'public."+dbTable+"', 'SELECT')::text FROM pg_catalog.pg_roles WHERE rolname = 'openbao_dbadmin'" {
				f.t.Errorf("the management role is asked %q", a["sql"])
			}
			return "result=ok\nanswer=" + f.mgmt + "\n"
		case a["sql"] == "SET ROLE openbao_dbadmin; SELECT count(*) FROM public."+dbTable:
			return "result=" + f.mgmtRead + "\n"
		case a["sql"] == "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = '"+dbDynUser+"'":
			f.polls++
			if !f.dropped && (f.goneAfter < 0 || f.polls <= f.goneAfter) {
				return "result=ok\nanswer=1\n"
			}
			return "result=ok\nanswer=0\n"
		}
	case "logins":
		out := ""
		for _, r := range f.loginRoles {
			out += "role=" + r + "\n"
		}
		n := 0
		for _, line := range strings.Split(a["values"], "\n") {
			i, v, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				f.t.Errorf("value %s is not base64", i)
			}
			for _, r := range f.loginRoles {
				if f.logins < 0 || n < f.logins {
					out += "tried=" + i + ":" + r + "\n"
				}
				n++
				if (r == "wordpress" && string(raw) == dbOwnerValue) || (r == "wordpress_app" && string(raw) == dbStatic1) {
					out += "opens=" + i + ":" + r + "\n"
				}
			}
		}
		return out + "logins=done\n"
	}
	f.t.Errorf("unexpected psql run %v", a)
	return ""
}

// dbFakeBao is the command bao of the server pod. FAKE_RESULT is the store's
// answer to the one operation of the script; empty refuses the login.
const dbFakeBao = `case "$1 $2 $3" in
"write -field=token auth/kubernetes/login")
	[ -n "$FAKE_RESULT" ] || exit 2
	echo s.token
	exit 0 ;;
esac
[ "$BAO_TOKEN" = s.token ] || { echo "no token" >&2; exit 2; }
case "$1 $2" in
"token revoke")
	echo "$3" >>"$FAKE_REVOKED"
	exit 0 ;;
"read -format=json"|"write -f")
	[ "$3" = "$FAKE_PATH" ] || { echo "unexpected path $3" >&2; exit 3; }
	case "$FAKE_RESULT" in
	ok) ;;
	denied) echo "Code: 403. Errors: permission denied" >&2; exit 2 ;;
	*) echo "Code: 500" >&2; exit 2 ;;
	esac
	[ "$1" = write ] || printf '{\n  "data": {\n    "password": "%s",\n    "username": "%s"\n  }\n}\n' "$FAKE_PASSWORD" "$FAKE_USER"
	exit 0 ;;
esac
echo "unexpected bao $*" >&2
exit 3
`

// bao runs the script of a server pod and applies what its token's revocation
// does in the store.
func (f *dbFake) bao(script string) ([]byte, error) {
	a := dbAssigns(strings.TrimPrefix(script, secBaoEnv), secDBBaoScript)
	dir := f.t.TempDir()
	bao, revoked := filepath.Join(dir, "bao"), filepath.Join(dir, "revoked")
	if err := os.WriteFile(bao, []byte(dbFakeBao), 0o600); err != nil {
		f.t.Fatal(err)
	}
	result := f.baoResult(a)
	cmd := exec.Command("sh", "-s")
	// The shell function bao stands in for the command bao of the pod.
	cmd.Stdin = strings.NewReader("bao() { sh \"$FAKE_BAO\" \"$@\"; }\n" + script)
	cmd.Env = append(os.Environ(), "FAKE_BAO="+bao, "FAKE_REVOKED="+revoked, "FAKE_RESULT="+result, "FAKE_PATH="+a["path"],
		"FAKE_USER="+dbDynUser, "FAKE_PASSWORD="+dbDynValue)
	out, err := cmd.Output()
	if b, readErr := os.ReadFile(revoked); readErr == nil { //nolint:gosec // G304: a file of the test's own folder
		if string(b) != "-self\n" {
			f.t.Errorf("the script revoked %q, want its own token once", b)
		}
		f.revoked = append(f.revoked, a["role"]+" "+a["op"]+" "+result)
		if a["op"] == "read" && result == "ok" {
			f.dropped = true
		}
	}
	return out, err
}

// baoResult is the store's answer to the operation of a script; empty refuses
// the login.
func (f *dbFake) baoResult(a map[string]string) string {
	sa := a["jwt"][strings.LastIndex(a["jwt"], ".")+1:]
	switch {
	case a["role"] == "workload" && a["op"] == "read" && a["path"] == "db/creds/gate-sec-g13.sec-g13-reader.wordpress.ro":
		return map[string]string{secDBReader: f.readerRead, secDBOther: f.otherRead}[sa]
	case a["role"] == "db-binder" && a["op"] == "rotate" && a["path"] == "db/rotate-role/"+dbStatic && sa == dbBinder:
		f.rotated = f.rotate == "ok"
		return f.rotate
	}
	return ""
}

func (f *dbFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	list := func(items ...obj) ([]byte, error) { return json.Marshal(obj{"items": items}) }
	ns := "-n " + secDBOrg + " "
	switch {
	case line == ns+"get helmreleases.helm.toolkit.fluxcd.io -l catalyst.openova.io/app="+secDBApp+" -o json":
		return []byte(`{"items":[{"metadata":{"name":"` + dbRelease + `","namespace":"` + secDBOrg + `"},"spec":{}}]}`), nil
	case line == ns+"get pods -l app.kubernetes.io/instance="+dbRelease+" -o json":
		return list(f.pod)
	case line == ns+"get secretproviderclasses.secrets-store.csi.x-k8s.io "+dbFull+"-db-password -o json":
		return json.Marshal(f.spc)
	case line == ns+"get clusters.postgresql.cnpg.io -o json":
		return list(f.clusters...)
	case line == ns+"get pods -l cnpg.io/cluster="+dbCluster+",cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		return []byte(f.primaries), nil
	case line == ns+"exec wp-0 -c wordpress -- cat /var/run/secrets/openova/db-password":
		return []byte(f.file() + "\n"), nil
	case line == ns+"exec -i "+dbPrimary+" -c postgres -- sh -s":
		b, _ := io.ReadAll(stdin)
		if !strings.HasSuffix(string(b), secDBPsqlScript) {
			f.t.Errorf("the primary runs another script")
		}
		return []byte(f.psql(dbAssigns(string(b), secDBPsqlScript))), nil
	case line == "-n openbao get pods -l app.kubernetes.io/name=openbao,component=server --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		return []byte("openbao-0"), nil
	case strings.HasPrefix(line, ns+"create token ") && strings.HasSuffix(line, " --duration=10m --audience=openbao"):
		return []byte("aaa.bbb." + args[4]), nil
	case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
		b, _ := io.ReadAll(stdin)
		wantBaoTLS(f.t, string(b))
		if !strings.HasSuffix(string(b), secDBBaoScript) {
			f.t.Errorf("the OpenBao pod runs another script")
		}
		return f.bao(string(b))
	case line == ns+"create serviceaccount "+secDBReader || line == ns+"create serviceaccount "+secDBOther:
		f.calls = append(f.calls, "sa "+args[4])
		return nil, nil
	case line == ns+"get secrets -o json":
		items := []obj{}
		for name, data := range f.secrets {
			items = append(items, obj{"metadata": obj{"name": name}, "data": data})
		}
		return list(items...)
	case line == ns+"get jobs -l app.kubernetes.io/name=openbao-db-binder -o json":
		items := []obj{}
		for _, sa := range f.jobs {
			items = append(items, obj{"spec": obj{"template": obj{"spec": obj{"serviceAccountName": sa}}}})
		}
		return list(items...)
	}
	f.t.Fatalf("unexpected kubectl %q", line)
	return nil, nil
}

func dbCheck(f *dbFake) secDBCheck {
	return secDBCheck{kubectl: f.kubectl,
		ensure: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "ensure "+slug)
			return nil
		},
		install: func(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any) error {
			f.calls = append(f.calls, "install "+org+" "+bp+" "+name)
			f.values = values
			return nil
		},
		remove: func(_ context.Context, _ *CheckContext, slug string) error {
			f.calls = append(f.calls, "remove "+slug)
			f.removed++
			return nil
		},
		waits: secDBWaits{rotation: 300 * time.Millisecond, gone: 300 * time.Millisecond, every: time.Millisecond}}
}

func runDB(t *testing.T, f *dbFake) (*runner, []string) {
	t.Helper()
	r := runCheck(t, "sec-db", dbCheck(f), &CheckContext{})
	names := []string{}
	for _, s := range r.run.Steps {
		names = append(names, string(s.Status)+" "+s.Name)
	}
	return r, names
}

func TestSecDBPasses(t *testing.T) {
	f := goodDB(t)
	r, steps := runDB(t, f)
	if failed := failedSteps(r); len(failed) != 0 || len(steps) != 9 {
		t.Fatalf("%d steps (want 9), failed: %q\n%s", len(steps), failed, strings.Join(steps, "\n"))
	}
	if got := strings.Join(f.calls, ", "); got != "ensure gate-sec-g13, install gate-sec-g13 bp-wordpress-tenant sec-g13-wp, sa sec-g13-reader, sa sec-g13-other, remove gate-sec-g13" {
		t.Errorf("helper calls %q", got)
	}
	b, _ := json.Marshal(f.values)
	if string(b) != `{"databaseCredentials":{"dynamic":[{"database":"wordpress","mode":"ro","serviceAccount":"sec-g13-reader","ttl":"2m"}]}}` {
		t.Errorf("the Application was installed with %s", b)
	}
	if !f.rotated || f.reads < 2 || f.polls != 3 {
		t.Errorf("rotated %v after %d reads; pg_roles polled %d times (want 3)", f.rotated, f.reads, f.polls)
	}
	// The token that read the dynamic user stays until its own time ends: with
	// it the store would drop the user before the login and before its lifetime.
	if got := strings.Join(f.revoked, ", "); f.dropped || got != "workload read denied, db-binder rotate ok" {
		t.Errorf("the dynamic user went with its token: %v; tokens revoked after: %q", f.dropped, got)
	}
}

// TestSecDBEvidenceHoldsNoPassword: no step writes a password or a token.
func TestSecDBEvidenceHoldsNoPassword(t *testing.T) {
	r, _ := runDB(t, goodDB(t))
	b, err := json.Marshal(r.run.Steps)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{dbStatic1, dbStatic2, dbDynValue, dbOwnerValue, "aaa.bbb."} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the evidence holds %q", secret)
		}
	}
	if failed := failedSteps(r); len(failed) != 0 {
		t.Errorf("failed: %q", failed)
	}
}

func TestSecDBFails(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	cases := []struct {
		name   string
		change func(f *dbFake)
		want   string
	}{
		{"the class reads the owner's mounted copy of SEC-213", func(f *dbFake) {
			f.spc["spec"].(obj)["parameters"].(obj)["objects"] = "- objectName: db-password\n  secretPath: mounted/data/gate-sec-g13/sa/" + dbFull + "/" + dbOwnerSec + "/e1\n"
		}, "not db/static-creds/gate-sec-g13." + dbFull + ".<database>"},
		{"WordPress logs in as the owner", func(f *dbFake) {
			f.pod["spec"].(obj)["containers"].([]any)[0].(obj)["env"] = []any{obj{"name": "WORDPRESS_DB_USER", "value": "wordpress"}}
		}, `logs in as "wordpress": not a role of its own beside the owner wordpress`},
		{"no primary instance", func(f *dbFake) { f.primaries = "" }, "has 0 running primary instances"},
		{"the mounted password is refused", func(f *dbFake) { f.staticOK = false }, `the mounted password as wordpress_app: login "refused"`},
		{"the static session does not take the owner's role", func(f *dbFake) { f.current = "wordpress_app" },
			`answer "wordpress_app/wordpress_app"; want ok and wordpress_app/wordpress`},
		{"the reader's read is refused", func(f *dbFake) { f.readerRead = "denied" }, `as gate-sec-g13/sec-g13-reader gave "denied"`},
		{"another service account reads the dynamic role", func(f *dbFake) { f.otherRead = "ok" }, `as gate-sec-g13/sec-g13-other gave "ok", not 403`},
		{"the management role is a superuser", func(f *dbFake) { f.mgmt = "true/false" }, `is "true/false" (ok), want false/false`},
		{"the management role may read the table", func(f *dbFake) { f.mgmt = "false/true" }, `is "false/true" (ok), want false/false`},
		{"a session in the management role reads the table", func(f *dbFake) { f.mgmtRead = "ok" }, `reading public.wp_commentmeta gave "ok", not permission denied`},
		{"a Secret holds the static password", func(f *dbFake) { f.secrets["copy"] = obj{"p": b64("x" + dbStatic1)} },
			"copy key p holds the static password"},
		{"a Secret value opens a session as a login role", func(f *dbFake) { f.loginRoles = append(f.loginRoles, "wordpress") },
			dbOwnerSec + " key password opens a session as wordpress"},
		{"fewer logins were tried than values and roles", func(f *dbFake) { f.logins = 3 }, "3 logins were tried, want 12 (3 values, 4 roles)"},
		{"no Secret is listed", func(f *dbFake) { f.secrets = map[string]obj{} }, "no Secret value was listed in namespace gate-sec-g13: nothing was measured"},
		{"the dynamic user stays", func(f *dbFake) { f.goneAfter = -1 }, "timed out"},
		{"the rotation is refused", func(f *dbFake) { f.rotate = "denied" }, `the rotation of db/rotate-role/` + dbStatic + ` as gate-sec-g13/` + dbBinder + ` gave "denied"`},
		{"the mounted file never changes", func(f *dbFake) { f.changeAt = -1 }, "did not change after the rotation"},
		{"the old password still opens a session", func(f *dbFake) { f.oldWorks = true }, `and the old one "ok"; want ok (wordpress_app/wordpress) and refused`},
		{"two binder identities", func(f *dbFake) { f.jobs = []string{dbBinder, "other-openbao-db-binder"} }, "want one identity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := goodDB(t)
			tc.change(f)
			r, _ := runDB(t, f)
			failed := failedSteps(r)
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

// TestSecDBInstallFails: an Application that never gets Ready runs no other
// step but the removal.
func TestSecDBInstallFails(t *testing.T) {
	f := goodDB(t)
	c := dbCheck(f)
	c.install = func(context.Context, *CheckContext, string, string, string, map[string]any) error {
		return errors.New("the Application sec-g13-wp in gate-sec-g13 is not Ready")
	}
	r := runCheck(t, "sec-db", c, &CheckContext{})
	if n := len(r.run.Steps); n != 2 || f.removed != 1 || !slices.Contains(failedSteps(r), "the Application sec-g13-wp in gate-sec-g13 is not Ready") {
		t.Errorf("%d steps, removed %d times, failed %q", n, f.removed, failedSteps(r))
	}
}

func TestSecDBAssigns(t *testing.T) {
	script := "op=login\ndb=" + shellQuote("word'press") + "\nvalues=" + shellQuote("0 YQ==\n1 Yg==") + "\n" + secDBPsqlScript
	got := dbAssigns(script, secDBPsqlScript)
	if fmt.Sprint(got) != fmt.Sprint(map[string]string{"op": "login", "db": "word'press", "values": "0 YQ==\n1 Yg=="}) {
		t.Errorf("assignments %v", got)
	}
}

func TestSecDBNeedsRegion(t *testing.T) {
	if err := (secDBCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
}

func TestSecDBRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() == secDBID {
			return
		}
	}
	t.Fatal("SEC-G13 is not registered")
}
