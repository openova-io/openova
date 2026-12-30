package kinds

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// dbEnv is the package's env with the two images of kind database.
var dbEnv = func() Env {
	e := env
	e.Images = maps.Clone(env.Images)
	e.Images["dbProxy"] = "r/access-db-proxy@sha256:cc"
	e.Images["toolPsql"] = "r/access-tool-psql@sha256:dd"
	e.Images["toolDbDesktop"] = "r/access-tool-db-desktop@sha256:ee"
	return e
}()

func dbTarget(m accessv1.DatabaseTarget, maxDuration string) *accessv1.AccessTarget {
	return &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindDatabase, Database: &m, Policy: accessv1.TargetPolicy{MaxDuration: maxDuration}}}
}

// TestDatabaseValidate: each rule of the database block alone, and their
// combinations, name exactly the fields they break; the window of a target of
// kind database is at most 55 minutes, and the default of one hour is too long.
func TestDatabaseValidate(t *testing.T) {
	ok := accessv1.DatabaseTarget{Engine: "postgresql", Cluster: "orders-pg", Database: "orders", Modes: []string{"ro", "rw"}}
	cases := []struct {
		name        string
		edit        func(*accessv1.DatabaseTarget)
		maxDuration string
		want        []string // the fields in error, in order
	}{
		{"postgresql, a cluster, a database, both modes, 55m", func(*accessv1.DatabaseTarget) {}, "55m", nil},
		{"no engine, read only, 5m", func(m *accessv1.DatabaseTarget) { m.Engine, m.Modes = "", []string{"rw"} }, "5m", nil},
		{"a cluster and a database of 50 characters", func(m *accessv1.DatabaseTarget) {
			m.Cluster, m.Database = "c"+strings.Repeat("1", 49), "_"+strings.Repeat("a", 49)
		}, "30m", nil},
		{"a window written in seconds", func(*accessv1.DatabaseTarget) {}, "3300s", nil},
		{"engine mysql", func(m *accessv1.DatabaseTarget) { m.Engine = "mysql" }, "55m", []string{"spec.database.engine"}},
		{"no cluster", func(m *accessv1.DatabaseTarget) { m.Cluster = "" }, "55m", []string{"spec.database.cluster"}},
		{"an upper-case cluster", func(m *accessv1.DatabaseTarget) { m.Cluster = "Orders" }, "55m", []string{"spec.database.cluster"}},
		{"a cluster with a dot", func(m *accessv1.DatabaseTarget) { m.Cluster = "orders.pg" }, "55m", []string{"spec.database.cluster"}},
		{"a cluster of 51 characters", func(m *accessv1.DatabaseTarget) { m.Cluster = "c" + strings.Repeat("1", 50) }, "55m", []string{"spec.database.cluster"}},
		{"no database", func(m *accessv1.DatabaseTarget) { m.Database = "" }, "55m", []string{"spec.database.database"}},
		{"a database with a hyphen", func(m *accessv1.DatabaseTarget) { m.Database = "order-s" }, "55m", []string{"spec.database.database"}},
		{"a database opening on a digit", func(m *accessv1.DatabaseTarget) { m.Database = "1orders" }, "55m", []string{"spec.database.database"}},
		{"a database with a quote", func(m *accessv1.DatabaseTarget) { m.Database = `orders"` }, "55m", []string{"spec.database.database"}},
		{"a database of 51 characters", func(m *accessv1.DatabaseTarget) { m.Database = "_" + strings.Repeat("a", 50) }, "55m", []string{"spec.database.database"}},
		{"no mode", func(m *accessv1.DatabaseTarget) { m.Modes = nil }, "55m", []string{"spec.database.modes"}},
		{"mode admin", func(m *accessv1.DatabaseTarget) { m.Modes = []string{"ro", "admin"} }, "55m", []string{"spec.database.modes[1]"}},
		{"mode ro twice", func(m *accessv1.DatabaseTarget) { m.Modes = []string{"ro", "ro"} }, "55m", []string{"spec.database.modes[1]"}},
		{"three modes", func(m *accessv1.DatabaseTarget) { m.Modes = []string{"ro", "rw", "ro"} }, "55m", []string{"spec.database.modes", "spec.database.modes[2]"}},
		{"the default window, one hour", func(*accessv1.DatabaseTarget) {}, "", []string{"spec.policy.maxDuration"}},
		{"a window of 56 minutes", func(*accessv1.DatabaseTarget) {}, "56m", []string{"spec.policy.maxDuration"}},
		{"a window of 55 minutes and a second", func(*accessv1.DatabaseTarget) {}, "55m1s", []string{"spec.policy.maxDuration"}},
		{"a window that is no duration", func(*accessv1.DatabaseTarget) {}, "soon", []string{"spec.policy.maxDuration"}},
		{"the desktop tool (ACC-213)", func(m *accessv1.DatabaseTarget) { m.Tools = []string{"desktop"} }, "55m", nil},
		{"the psql tool named", func(m *accessv1.DatabaseTarget) { m.Tools = []string{"psql"} }, "55m", nil},
		{"an unknown tool", func(m *accessv1.DatabaseTarget) { m.Tools = []string{"dbeaver"} }, "55m", []string{"spec.database.tools[0]"}},
		{"two tools", func(m *accessv1.DatabaseTarget) { m.Tools = []string{"psql", "desktop"} }, "55m", []string{"spec.database.tools"}},
		{"everything wrong at once", func(m *accessv1.DatabaseTarget) {
			m.Engine, m.Cluster, m.Database, m.Modes = "oracle", "", "A", []string{"sa"}
		}, "2h", []string{"spec.database.engine", "spec.database.cluster", "spec.database.database", "spec.database.modes[0]", "spec.policy.maxDuration"}},
	}
	for _, c := range cases {
		m := ok
		m.Modes = slices.Clone(ok.Modes)
		c.edit(&m)
		var got []string
		for _, e := range (database{}).Validate(dbTarget(m, c.maxDuration)) {
			got = append(got, e.Field)
			if e.Detail == "" && e.Type != "FieldValueTooMany" && e.Type != "FieldValueDuplicate" && e.Type != "FieldValueNotSupported" {
				t.Errorf("%s: the error on %s says nothing", c.name, e.Field)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the fields in error are %v, want %v", c.name, got, c.want)
		}
	}
	errs := (database{}).Validate(dbTarget(ok, "1h"))
	if len(errs) != 1 || errs[0].Detail != "a target of kind database allows a window of at most 55m" || errs[0].BadValue != "1h0m0s" {
		t.Fatalf("a window of one hour: %v", errs)
	}
	if errs := (database{}).Validate(&accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindDatabase}}); len(errs) != 1 || errs[0].Field != "spec.database" {
		t.Fatalf("a target of kind database without its block: %v", errs)
	}
}

// TestDatabasePlan: the plan of a session is the target's namespace, the login
// role of 55 minutes, the dynamic user of the session's mode read once as two
// files and a client certificate for the tool container of this pod alone;
// guacd runs psql in that container through the exec proxy; the proxy holds
// the user, the tool reaches it on the loopback without a password; the pod
// may send to the cluster's pods on 5432 and to the exec proxy.
func TestDatabasePlan(t *testing.T) {
	block := accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro", "rw"}}
	objects := func(mode string) []Object {
		creds := "db/creds/acme.access-session.orders." + mode
		args := map[string]string{"common_name": "session-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11", "ttl": "5m",
			"uri_sans": "urn:openova:access:exec:acme:access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11:tool"}
		return []Object{{Name: "db-username", Path: creds, Method: "GET", Key: "username"}, {Name: "db-password", Path: creds, Method: "GET", Key: "password"},
			{Name: "db-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"},
			{Name: "exec-cert", Path: "pki/issue/access-exec-self", Method: "PUT", Key: "certificate", Args: args},
			{Name: "exec-key", Path: "pki/issue/access-exec-self", Method: "PUT", Key: "private_key", Args: args}}
	}
	params := map[string]string{"hostname": "k8s-ws-proxy.catalyst-system.svc.cluster.local", "port": "8443", "use-ssl": "true", "ca-cert": proxyCA.pem,
		"namespace": "acme", "pod": "access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11", "container": "tool", "exec-command": "/usr/bin/psql"}
	egress := []EgressRule{Rule("acme", "cnpg.io/cluster", "orders-pg", "5432"), Rule("catalyst-system", "app.kubernetes.io/instance", "k8s-ws-proxy", "8443")}
	noCA, noImages, noProxy := dbEnv, dbEnv, dbEnv
	noCA.ProxyCA = ""
	noImages.Images = maps.Clone(dbEnv.Images)
	delete(noImages.Images, "toolPsql")
	noProxy.Images = maps.Clone(dbEnv.Images)
	delete(noProxy.Images, "dbProxy")
	cases := []struct {
		name    string
		m       accessv1.DatabaseTarget
		account string
		env     Env
		mode    string // the mode whose user the plan reads; "" when the plan fails
		err     string
	}{
		{"read only", block, "ro", dbEnv, "ro", ""},
		{"read and write", block, "rw", dbEnv, "rw", ""},
		{"a mode the target does not list", accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}, "rw", dbEnv, "",
			`target acme/orders: account "rw" is not one of its modes ro`},
		{"no account", block, "", dbEnv, "", `target acme/orders: account "" is not one of its modes ro, rw`},
		{"a target that breaks its rules", accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "Orders", Modes: []string{"ro"}}, "ro", dbEnv, "",
			"target acme/orders: spec.database.database: Invalid value"},
		{"no exec proxy authority", block, "ro", noCA, "", "the exec proxy's authority: "},
		{"no psql image", block, "ro", noImages, "", "the images of the database proxy and of psql are not set (ACCESS_IMAGE_DB_PROXY, ACCESS_IMAGE_TOOL_PSQL)"},
		{"no database proxy image", block, "ro", noProxy, "", "the images of the database proxy and of psql are not set (ACCESS_IMAGE_DB_PROXY, ACCESS_IMAGE_TOOL_PSQL)"},
	}
	k, ok := Get(accessv1.KindDatabase)
	if !ok {
		t.Fatal("kind database is not registered")
	}
	for _, c := range cases {
		got, err := k.Plan(dbTarget(c.m, "55m"), sshSession(c.account), HostPod{}, c.env)
		if c.mode == "" {
			if err == nil || !strings.HasPrefix(err.Error(), c.err) {
				t.Errorf("%s: the error is %v, want one opening on %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		extra := got.Extra
		got.Extra = nil
		want := Plan{PodNamespace: "acme", RoleName: "access-session-db", Protocol: "kubernetes", Objects: objects(c.mode), Params: params,
			ParamFiles: map[string]string{"client-cert": "exec-cert", "client-key": "exec-key"}, Terminal: true, Egress: egress}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the plan is\n%+v\nwant\n%+v", c.name, got, want)
		}
		if len(extra) != 2 {
			t.Fatalf("%s: the plan adds %d containers, want db-proxy and tool", c.name, len(extra))
		}
		proxy, tool := extra[0], extra[1]
		checks := map[string]bool{
			"db-proxy runs the proxy on the cluster's rw service": proxy.Name == "db-proxy" && proxy.Image == "r/access-db-proxy@sha256:cc" &&
				slices.Equal(proxy.Command, []string{"/usr/bin/db-proxy"}) &&
				slices.Equal(proxy.Args, []string{"-host", "orders-pg-rw.acme.svc", "-database", "orders", "-creds", "/var/run/secrets/openova"}),
			"db-proxy mounts the credentials read-only and the memory tmp": reflect.DeepEqual(proxy.VolumeMounts,
				[]corev1.VolumeMount{{Name: "creds", MountPath: "/var/run/secrets/openova", ReadOnly: true}, {Name: "tmp", MountPath: "/tmp"}}),
			"db-proxy has no environment":        len(proxy.Env) == 0 && len(proxy.EnvFrom) == 0,
			"db-proxy 10m, 16Mi, at most 64Mi":   proxy.Resources.Requests.Cpu().String() == "10m" && proxy.Resources.Requests.Memory().String() == "16Mi" && proxy.Resources.Limits.Memory().String() == "64Mi",
			"tool holds, psql's image, no mount": tool.Name == "tool" && tool.Image == "r/access-tool-psql@sha256:dd" && slices.Equal(tool.Command, []string{"/usr/bin/hold"}) && len(tool.Args) == 0 && len(tool.VolumeMounts) == 0,
			"tool 10m, 32Mi, at most 256Mi":      tool.Resources.Requests.Cpu().String() == "10m" && tool.Resources.Requests.Memory().String() == "32Mi" && tool.Resources.Limits.Memory().String() == "256Mi",
		}
		for what, fine := range checks {
			if !fine {
				t.Errorf("%s: %s: %+v", c.name, what, extra)
			}
		}
		wantEnv := []corev1.EnvVar{{Name: "PGHOST", Value: "127.0.0.1"}, {Name: "PGPORT", Value: "6432"}, {Name: "PGUSER", Value: "session"},
			{Name: "PGDATABASE", Value: "orders"}, {Name: "PGSSLMODE", Value: "disable"}, {Name: "PGAPPNAME", Value: "access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"},
			{Name: "PGCONNECT_TIMEOUT", Value: "10"}, {Name: "PSQL_PAGER", Value: ""}, {Name: "PSQL_HISTORY", Value: "/dev/null"}, {Name: "PSQLRC", Value: "/dev/null"},
			{Name: "HOME", Value: "/nonexistent"}, {Name: "TERM", Value: "linux"}}
		if !reflect.DeepEqual(tool.Env, wantEnv) {
			t.Errorf("%s: the tool's environment is %v, want %v", c.name, tool.Env, wantEnv)
		}
		for _, v := range tool.Env {
			if strings.Contains(strings.ToLower(v.Name), "password") || v.Name == "PGPASSFILE" || v.ValueFrom != nil {
				t.Errorf("%s: the tool's environment names a password: %s", c.name, v.Name)
			}
		}
	}
}

// TestDatabasePod: the session pod of kind database runs in the target's
// namespace as access-session, with guacd, the agent, db-proxy and tool, each
// hardened and by digest; only the agent and db-proxy mount the credentials;
// the policy lets it send to the controller, the cluster's pods on 5432 and
// the exec proxy; the mount class asks the login role of 55 minutes.
func TestDatabasePod(t *testing.T) {
	s := sshSession("ro")
	p, err := (database{}).Plan(dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}, "55m"), s, HostPod{}, dbEnv)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindDatabase, p, s, dbEnv, t0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
		x := c.SecurityContext
		if x == nil || *x.AllowPrivilegeEscalation || !*x.ReadOnlyRootFilesystem || !slices.Equal(x.Capabilities.Drop, []corev1.Capability{"ALL"}) || !strings.Contains(c.Image, "@sha256:") {
			t.Errorf("container %s is not hardened or not by digest: %+v %s", c.Name, x, c.Image)
		}
		creds := slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "creds" })
		if creds != (c.Name == "agent" || c.Name == "db-proxy") {
			t.Errorf("container %s mounts the credentials: %v", c.Name, creds)
		}
	}
	if !slices.Equal(names, []string{"db-proxy", "tool", "guacd", "agent"}) || pod.Namespace != "acme" || pod.Spec.ServiceAccountName != "access-session" ||
		pod.Labels[LabelKind] != "database" || pod.Name != objName {
		t.Fatalf("the session pod is %s/%s %v %v", pod.Namespace, pod.Name, names, pod.Labels)
	}
	b, _ := json.Marshal(Policy(accessv1.KindDatabase, p, s, dbEnv).Object["spec"].(map[string]any)["egress"])
	want := `[{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"cnpg.io/cluster":"orders-pg","io.kubernetes.pod.namespace":"acme"}}],"toPorts":[{"ports":[{"port":"5432","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/instance":"k8s-ws-proxy","io.kubernetes.pod.namespace":"catalyst-system"}}],"toPorts":[{"ports":[{"port":"8443","protocol":"TCP"}]}]}]`
	if string(b) != want {
		t.Fatalf("the egress of the session is\n%s\nwant\n%s", b, want)
	}
	mc := MountClass(accessv1.KindDatabase, p, s)
	params, _ := mc.Object["spec"].(map[string]any)["parameters"].(map[string]any)
	if mc.GetNamespace() != "acme" || params["roleName"] != "access-session-db" || !strings.Contains(params["objects"].(string), `"secretPath":"db/creds/acme.access-session.orders.ro"`) {
		t.Fatalf("the mount class is %s %v", mc.GetNamespace(), params)
	}
	var cfg Config
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	if cfg.Kind != "database" || cfg.Protocol != "kubernetes" || cfg.Params["exec-command"] != "/usr/bin/psql" || cfg.Params["container"] != "tool" || cfg.ParamFiles["client-key"] != "exec-key" {
		t.Fatalf("the agent configuration is %+v", cfg)
	}
}

// TestDatabaseDesktopPlan (ACC-213): a target whose tool is desktop runs the
// desktop image as tool, which xinit starts as Xvnc on the loopback and the
// supervisor with pgweb on the proxy's loopback port and Chromium on pgweb's
// page alone; guacd shows it over VNC; the pod reads the user of the mode and
// the accessor but no exec certificate, needs no exec proxy authority and
// sends to the cluster alone; the desktop's image must be set.
func TestDatabaseDesktopPlan(t *testing.T) {
	block := accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro", "rw"}, Tools: []string{"desktop"}}
	noCA, noDesktop, noProxy := dbEnv, dbEnv, dbEnv
	noCA.ProxyCA = ""
	noDesktop.Images = maps.Clone(dbEnv.Images)
	delete(noDesktop.Images, "toolDbDesktop")
	noProxy.Images = maps.Clone(dbEnv.Images)
	delete(noProxy.Images, "dbProxy")
	for name, e := range map[string]Env{"no desktop image": noDesktop, "no database proxy image": noProxy} {
		if _, err := (database{}).Plan(dbTarget(block, "55m"), sshSession("ro"), HostPod{}, e); err == nil ||
			err.Error() != "the images of the database proxy and of the desktop client are not set (ACCESS_IMAGE_DB_PROXY, ACCESS_IMAGE_TOOL_DB_DESKTOP)" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, e := range []Env{dbEnv, noCA} {
		got, err := (database{}).Plan(dbTarget(block, "55m"), sshSession("rw"), HostPod{}, e)
		if err != nil {
			t.Fatal(err)
		}
		extra := got.Extra
		got.Extra = nil
		lease := "db/creds/acme.access-session.orders.rw"
		want := Plan{PodNamespace: "acme", RoleName: "access-session-db", Protocol: "vnc",
			Objects: []Object{{Name: "db-username", Path: lease, Method: "GET", Key: "username"}, {Name: "db-password", Path: lease, Method: "GET", Key: "password"},
				{Name: "db-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"}},
			Params: map[string]string{"hostname": "127.0.0.1", "port": "5900"}, ParamFiles: map[string]string{},
			Egress: []EgressRule{Rule("acme", "cnpg.io/cluster", "orders-pg", "5432")}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("the plan is\n%+v\nwant\n%+v", got, want)
		}
		if len(extra) != 2 || extra[0].Name != "db-proxy" || extra[0].Image != "r/access-db-proxy@sha256:cc" {
			t.Fatalf("the plan adds %+v, want db-proxy and tool", extra)
		}
		tool := extra[1]
		wantArgs := []string{"/usr/local/bin/access-db-desktop", "-serve=127.0.0.1:6434", "/usr/local/bin/pgweb",
			"--url=postgres://session@127.0.0.1:6432/orders?sslmode=disable&application_name=access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11",
			"--bind=127.0.0.1", "--listen=6434", "--skip-open", "--lock-session", "--no-ssh", "--open-retry=50", "--open-retry-delay=1",
			":::", "/usr/local/bin/access-browser-launcher", "-policy=/etc/access-tool-db-desktop/session.json", "-managed=/tmp/policies",
			"/usr/lib/chromium/chromium", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-quic", "--disable-background-networking",
			"--kiosk", "--no-first-run", "--no-default-browser-check", "--window-position=0,0", "--window-size=1280,800",
			"--user-data-dir=/tmp/browser", "--disk-cache-size=67108864", "--host-resolver-rules=MAP * ~NOTFOUND",
			"--proxy-server=http://127.0.0.1:9", "--proxy-bypass-list=<-loopback>;127.0.0.1:6434", "http://127.0.0.1:6434/",
			"--", "/usr/bin/Xvnc", ":0", "-rfbport", "5900", "-localhost", "-SecurityTypes", "None", "-nolisten", "tcp", "-geometry", "1280x800", "-depth", "24"}
		checks := map[string]bool{
			"tool is the desktop image under xinit": tool.Name == "tool" && tool.Image == "r/access-tool-db-desktop@sha256:ee" && slices.Equal(tool.Command, []string{"/usr/bin/xinit"}),
			"tool mounts the memory tmp alone":      reflect.DeepEqual(tool.VolumeMounts, []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}),
			"tool's environment names no password":  reflect.DeepEqual(tool.Env, []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}, {Name: "XDG_CACHE_HOME", Value: "/tmp/.cache"}}),
			"tool 100m, 256Mi, at most 1Gi":         tool.Resources.Requests.Cpu().String() == "100m" && tool.Resources.Requests.Memory().String() == "256Mi" && tool.Resources.Limits.Memory().String() == "1Gi",
		}
		for what, fine := range checks {
			if !fine {
				t.Errorf("%s: %+v", what, tool)
			}
		}
		if !slices.Equal(tool.Args, wantArgs) {
			t.Errorf("the tool's arguments are\n%q\nwant\n%q", tool.Args, wantArgs)
		}
	}
}

// TestDatabaseDesktopPod (ACC-213): the session pod of the desktop keeps the
// four containers and the label database, which the agent reads; only the agent
// and db-proxy mount the credentials; the policy lets it send to the
// controller and the cluster's pods on 5432 alone; the agent shows VNC.
func TestDatabaseDesktopPod(t *testing.T) {
	s := sshSession("ro")
	p, err := (database{}).Plan(dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}, Tools: []string{"desktop"}}, "55m"), s, HostPod{}, dbEnv)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindDatabase, p, s, dbEnv, t0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
		x := c.SecurityContext
		if x == nil || *x.AllowPrivilegeEscalation || !*x.ReadOnlyRootFilesystem || !slices.Equal(x.Capabilities.Drop, []corev1.Capability{"ALL"}) || !strings.Contains(c.Image, "@sha256:") {
			t.Errorf("container %s is not hardened or not by digest: %+v %s", c.Name, x, c.Image)
		}
		if creds := slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "creds" }); creds != (c.Name == "agent" || c.Name == "db-proxy") {
			t.Errorf("container %s mounts the credentials: %v", c.Name, creds)
		}
	}
	if !slices.Equal(names, []string{"db-proxy", "tool", "guacd", "agent"}) || pod.Labels[LabelKind] != "database" {
		t.Fatalf("the session pod is %v %v", names, pod.Labels)
	}
	b, _ := json.Marshal(Policy(accessv1.KindDatabase, p, s, dbEnv).Object["spec"].(map[string]any)["egress"])
	want := `[{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"cnpg.io/cluster":"orders-pg","io.kubernetes.pod.namespace":"acme"}}],"toPorts":[{"ports":[{"port":"5432","protocol":"TCP"}]}]}]`
	if string(b) != want {
		t.Fatalf("the egress of the session is\n%s\nwant\n%s", b, want)
	}
	var cfg Config
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	if cfg.Kind != "database" || cfg.Protocol != "vnc" || cfg.Params["port"] != "5900" || len(cfg.ParamFiles) != 0 {
		t.Fatalf("the agent configuration is %+v", cfg)
	}
}

// TestDatabaseDesktopImage (ACC-213): the image puts the policy, pgweb, the
// supervisor and Chromium where the plan names them, links Chromium's managed
// policy folder to the folder the plan's launcher writes it to, and the policy
// allows pgweb's page alone, with no developer tools, no download and no
// printing.
func TestDatabaseDesktopImage(t *testing.T) {
	dir := "../../../../cmd/access-session-agent/images/tool-db-desktop/"
	b, err := os.ReadFile(dir + "session.json")
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		URLAllowlist, URLBlocklist []string
		DeveloperToolsAvailability int
		DownloadRestrictions       int
		PrintingEnabled            *bool
	}
	if err := json.Unmarshal(b, &policy); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(policy.URLAllowlist, []string{"http://127.0.0.1:" + desktopPort}) || !slices.Equal(policy.URLBlocklist, []string{"*"}) ||
		policy.DeveloperToolsAvailability != 2 || policy.DownloadRestrictions != 3 || policy.PrintingEnabled == nil || *policy.PrintingEnabled {
		t.Fatalf("the desktop's policy is %+v", policy)
	}
	cf, err := os.ReadFile(dir + "Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The folder the plan's launcher writes the policy to is the one the image
	// links Chromium's managed policy folder to, and the plan's Chromium is the
	// one the image holds.
	args := desktopTool("image", "app", "access-x", corev1.ResourceRequirements{}).Args
	var managed, browser string
	for i, a := range args {
		if m, ok := strings.CutPrefix(a, "-managed="); ok && i+1 < len(args) {
			managed, browser = m, args[i+1]
		}
	}
	if managed == "" || !strings.HasPrefix(managed, "/tmp/") {
		t.Fatalf("the plan's launcher writes the managed policy to %q, not under the session's /tmp", managed)
	}
	for _, s := range []string{"ln -s " + managed + " /etc/chromium/policies/managed ", `test "$(readlink /etc/chromium/policies/managed)" = ` + managed + "\n", "test -x " + browser + " "} {
		if !strings.Contains(string(cf), s) {
			t.Errorf("the desktop's image does not hold %q", s)
		}
	}
	for _, path := range []string{" " + desktopPolicy + "\n", "test -x " + desktopClient + " ", "test -x " + desktopSupervise + " ", "test -x " + webLauncher + " "} {
		if !strings.Contains(string(cf), path) {
			t.Errorf("the desktop's image does not hold %q", path)
		}
	}
}

// TestDatabaseCredsPath: the path is the binder's role for the target
// namespace's access-session, the database and the mode.
func TestDatabaseCredsPath(t *testing.T) {
	tg := dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders_main", Modes: []string{"rw"}}, "55m")
	if got := DatabaseCredsPath(tg, "rw"); got != "db/creds/acme.access-session.orders_main.rw" {
		t.Fatalf("the path is %s", got)
	}
}
