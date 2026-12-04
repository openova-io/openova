package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The names bp-chargeback renders for release chargeback (kit slot 13f), and
// the values of the fake engine.
const (
	svcPrimary    = "chargeback-pg-1"
	svcUser1      = "v-kubernet-chargeba-AbCdEfGhIj-1700000000"
	svcUser2      = "v-kubernet-chargeba-KlMnOpQrSt-1700000450"
	svcOwnerValue = "Q7wTz0pLm3XcV9bN2sDf4GhJ6kRy8uIo"
	svcKey        = "c2VlZGVkLWtleS1vZi10aGlydHktdHdvLWJ5dGVzISE="
)

// svcFake answers kubectl for check SEC-G15: the engine's Deployment, the
// Cluster's primary instance running secDBPsqlScript, and the Secrets.
type svcFake struct {
	t          *testing.T
	dep        obj
	primaries  string
	result     string   // of the session listing
	sessions   string   // its answer
	loginRoles []string // pg_roles with rolcanlogin
	opens      map[string]string
	secrets    map[string]obj
	sqls       []string
}

func goodSvc(t *testing.T) *svcFake {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	return &svcFake{t: t, primaries: svcPrimary, result: "ok",
		sessions:   svcUser1 + ":true:true," + svcUser2 + ":true:true",
		loginRoles: []string{"openbao_dbadmin", "postgres", "streaming_replica", svcUser1, svcUser2},
		opens:      map[string]string{},
		dep: obj{"spec": obj{"replicas": 2, "template": obj{"spec": obj{"serviceAccountName": "chargeback",
			"containers": []any{obj{"name": "chargeback", "env": []any{
				obj{"name": "LISTEN_ADDR", "value": ":8080"},
				obj{"name": "DATABASE_URL", "value": "postgres://chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback?sslmode=require"},
				obj{"name": "DATABASE_OPENBAO_ROLE", "value": "chargeback.chargeback.chargeback.rw"},
				obj{"name": "OPENBAO_ADDR", "value": "http://openbao.openbao.svc.cluster.local:8200"},
				obj{"name": "BILLING_HOOK_CALLBACK_SECRET", "valueFrom": obj{"secretKeyRef": obj{"name": "chargeback-gateway-callback", "key": "BILLING_HOOK_CALLBACK_SECRET"}}},
			}}}}}},
			"status": obj{"availableReplicas": 2}},
		secrets: map[string]obj{
			"chargeback-pg-app":           {"username": b64("chargeback"), "password": b64(svcOwnerValue)},
			"chargeback-app-key":          {"APP_ENCRYPTION_KEY": b64(svcKey)},
			"chargeback-gateway-callback": {"BILLING_HOOK_CALLBACK_SECRET": b64("another-value")},
		}}
}

func (f *svcFake) psql(a map[string]string) string {
	switch a["op"] {
	case "super":
		f.sqls = append(f.sqls, a["db"]+": "+a["sql"])
		if a["db"] != "chargeback" || a["sql"] != secSvcSQL("chargeback") {
			f.t.Errorf("the primary is asked %q in %q", a["sql"], a["db"])
		}
		return "result=" + f.result + "\nanswer=" + f.sessions + "\n"
	case "logins":
		out := ""
		for _, r := range f.loginRoles {
			out += "role=" + r + "\n"
		}
		for _, line := range strings.Split(a["values"], "\n") {
			i, v, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			raw, _ := base64.StdEncoding.DecodeString(v)
			for _, r := range f.loginRoles {
				out += "tried=" + i + ":" + r + "\n"
				if f.opens[string(raw)] == r {
					out += "opens=" + i + ":" + r + "\n"
				}
			}
		}
		return out + "logins=done\n"
	}
	f.t.Errorf("unexpected psql run %v", a)
	return ""
}

func (f *svcFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	ns := "-n chargeback "
	switch line {
	case ns + "get deployment chargeback -o json":
		return json.Marshal(f.dep)
	case ns + "get pods -l cnpg.io/cluster=chargeback-pg,cnpg.io/instanceRole=primary --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		return []byte(f.primaries), nil
	case ns + "exec -i " + svcPrimary + " -c postgres -- sh -s":
		b, _ := io.ReadAll(stdin)
		if !strings.HasSuffix(string(b), secDBPsqlScript) {
			f.t.Errorf("the primary runs another script")
		}
		return []byte(f.psql(dbAssigns(string(b), secDBPsqlScript))), nil
	case ns + "get secrets -o json":
		items := []obj{}
		for name, data := range f.secrets {
			items = append(items, obj{"metadata": obj{"name": name}, "data": data})
		}
		return json.Marshal(obj{"items": items})
	}
	f.t.Fatalf("unexpected kubectl %q", line)
	return nil, nil
}

func runSvc(t *testing.T, f *svcFake) (*runner, []string) {
	t.Helper()
	r := runCheck(t, "sec-svc", secSvcCheck{kubectl: f.kubectl}, &CheckContext{})
	names := []string{}
	for _, s := range r.run.Steps {
		names = append(names, string(s.Status)+" "+s.Name)
	}
	return r, names
}

func TestSecServicePasses(t *testing.T) {
	f := goodSvc(t)
	r, steps := runSvc(t, f)
	if failed := failedSteps(r); len(failed) != 0 || len(steps) != 3 {
		t.Fatalf("%d steps (want 3), failed: %q\n%s", len(steps), failed, strings.Join(steps, "\n"))
	}
	if len(f.sqls) != 1 {
		t.Errorf("the sessions were listed %d times, want 1", len(f.sqls))
	}
	ev := r.run.Steps[1].Evidence
	if got, _ := json.Marshal(ev["users"]); string(got) != `["`+svcUser1+`","`+svcUser2+`"]` {
		t.Errorf("the evidence of the sessions names %s", got)
	}
}

// TestSecServiceEvidenceHoldsNoPassword: no step writes a Secret's value.
func TestSecServiceEvidenceHoldsNoPassword(t *testing.T) {
	r, _ := runSvc(t, goodSvc(t))
	b, err := json.Marshal(r.run.Steps)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{svcOwnerValue, svcKey, "another-value"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the evidence holds %q", secret)
		}
	}
}

func TestSecServiceFails(t *testing.T) {
	env := func(f *svcFake) []any {
		return f.dep["spec"].(obj)["template"].(obj)["spec"].(obj)["containers"].([]any)[0].(obj)["env"].([]any)
	}
	setEnv := func(f *svcFake, name string, e obj) {
		list := env(f)
		for i, x := range list {
			if x.(obj)["name"] == name {
				list[i] = e
			}
		}
	}
	cases := []struct {
		name   string
		change func(f *svcFake)
		want   string
	}{
		{"one replica of two available", func(f *svcFake) { f.dep["status"] = obj{"availableReplicas": 1} }, "has 1 of 2 replicas available"},
		{"no container chargeback", func(f *svcFake) {
			f.dep["spec"].(obj)["template"].(obj)["spec"].(obj)["containers"].([]any)[0].(obj)["name"] = "app"
		}, "has no container chargeback"},
		{"no OpenBao role", func(f *svcFake) { setEnv(f, "DATABASE_OPENBAO_ROLE", obj{"name": "X"}) },
			`DATABASE_OPENBAO_ROLE is "", not chargeback.chargeback.chargeback.rw`},
		{"the role of another service account", func(f *svcFake) {
			setEnv(f, "DATABASE_OPENBAO_ROLE", obj{"name": "DATABASE_OPENBAO_ROLE", "value": "chargeback.reports.chargeback.rw"})
		}, `DATABASE_OPENBAO_ROLE is "chargeback.reports.chargeback.rw"`},
		{"a password in the address", func(f *svcFake) {
			setEnv(f, "DATABASE_URL", obj{"name": "DATABASE_URL", "value": "postgres://chargeback:pw@chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback"})
		}, "DATABASE_URL carries a user or a password"},
		{"a password parameter", func(f *svcFake) {
			setEnv(f, "DATABASE_URL", obj{"name": "DATABASE_URL", "value": "postgres://chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback?password=pw"})
		}, "DATABASE_URL carries a user or a password"},
		{"the address from a Secret", func(f *svcFake) {
			setEnv(f, "DATABASE_URL", obj{"name": "DATABASE_URL", "valueFrom": obj{"secretKeyRef": obj{"name": "chargeback-db-dsn", "key": "DATABASE_URL"}}})
		}, "DATABASE_URL is read from another object"},
		{"a host that is no Cluster's -rw Service", func(f *svcFake) {
			setEnv(f, "DATABASE_URL", obj{"name": "DATABASE_URL", "value": "postgres://pg.example.test:5432/chargeback"})
		}, `names host "pg.example.test"`},
		{"no primary instance", func(f *svcFake) { f.primaries = "" }, "has 0 running primary instances"},
		{"the sessions cannot be listed", func(f *svcFake) { f.result = "error" }, `could not be listed in chargeback-pg-1 ("error")`},
		{"no session", func(f *svcFake) { f.sessions = "" }, "the engine is not connected, nothing was measured"},
		{"a session as the owner", func(f *svcFake) { f.sessions = "chargeback:true:true," + svcUser1 + ":true:true" }, "not users OpenBao issued (<user>:<member of chargeback_rw>:<valid until at most 24h ahead>): chargeback:true:true"},
		{"a user not in chargeback_rw", func(f *svcFake) { f.sessions = svcUser1 + ":false:true" }, ": " + svcUser1 + ":false:true"},
		{"a user valid with no end", func(f *svcFake) { f.sessions = svcUser1 + ":true:false" }, ": " + svcUser1 + ":true:false"},
		{"a Secret value opens a session", func(f *svcFake) { f.opens[svcOwnerValue] = svcUser1 },
			"chargeback-pg-app key password opens a session as " + svcUser1},
		{"no Secret is listed", func(f *svcFake) { f.secrets = map[string]obj{} }, "no Secret value was listed in namespace chargeback: nothing was measured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := goodSvc(t)
			tc.change(f)
			r, _ := runSvc(t, f)
			failed := failedSteps(r)
			if len(failed) == 0 {
				t.Fatal("the check passed")
			}
			if all := strings.Join(failed, "\n"); !strings.Contains(all, tc.want) {
				t.Errorf("no failed step says %q; failed: %q", tc.want, failed)
			}
		})
	}
}

func TestSecServiceSQL(t *testing.T) {
	want := "SELECT coalesce(string_agg(DISTINCT a.usename || ':' || pg_catalog.pg_has_role(a.usename, 'chargeback_rw', 'MEMBER')::text || ':' || " +
		"coalesce((r.rolvaliduntil > now() AND r.rolvaliduntil <= now() + interval '24 hours')::text, 'false'), ','), '') " +
		"FROM pg_catalog.pg_stat_activity a JOIN pg_catalog.pg_roles r ON r.rolname = a.usename " +
		"WHERE a.datname = 'chargeback' AND a.backend_type = 'client backend' AND a.pid <> pg_catalog.pg_backend_pid() AND a.usename <> 'postgres'"
	if got := secSvcSQL("chargeback"); got != want {
		t.Errorf("the session listing is\n%s\nwant\n%s", got, want)
	}
}

func TestSecServiceNeedsRegion(t *testing.T) {
	if err := (secSvcCheck{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("no region: %v", err)
	}
}

func TestSecServiceRegistered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() == secSvcID {
			return
		}
	}
	t.Fatal("SEC-G15 is not registered")
}
