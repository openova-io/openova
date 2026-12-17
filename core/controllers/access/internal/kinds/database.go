package kinds

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The bounds of a target of kind database, the same as its definition's
// (platform/guacamole/chart/crds/accesstarget.yaml).
const (
	maxDatabaseName = 50
	maxModes        = 2
)

// The session's database proxy listens on the pod's loopback alone, at this
// port, for the user proxyUser, which needs no password: only the containers
// of the session pod reach the loopback. The proxy is
// core/cmd/access-session-agent/internal/dbproxy, which holds the same values.
const (
	proxyPort = "6432"
	proxyUser = "session"
)

// The desktop tool (ACC-213): access-db-desktop starts pgweb, an open-source
// web client of PostgreSQL, on the pod's loopback at desktopPort, connected to
// the proxy as proxyUser, then the browser launcher with Chromium on that page
// alone, under Xvnc on 5900 of the loopback, which guacd shows. The policy
// file is the image's (core/cmd/access-session-agent/images/tool-db-desktop).
const (
	desktopPort      = "6434"
	desktopSupervise = "/usr/local/bin/access-db-desktop"
	desktopClient    = "/usr/local/bin/pgweb"
	desktopPolicy    = "/etc/access-tool-db-desktop/session.json"
)

// DatabaseRole is the OpenBao Kubernetes login role of a database session's
// pod (platform/openbao/chart/templates/_config.tpl). The controller revokes a
// token at a session's close only when OpenBao names it a login of this role,
// of the pod's service account, in the pod's namespace (ACC-132).
const DatabaseRole = "access-session-db"

// databaseName is a database as the OpenBao binder names it.
var databaseName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// database is kind database: psql in a container of the session pod that has
// no shell, connected over the pod's loopback to a sidecar that holds the
// dynamic user the OpenBao database engine issued for the session's mode. The
// pod runs in the target's own namespace, beside the database, as the
// namespace's service account access-session; the person never sees the
// user's password, and the user is dropped when the session closes and the
// controller revokes the pod's token, at the latest when its lease ends.
type database struct{}

func init() { Register(database{}) }

func (database) Name() string { return accessv1.KindDatabase }

// DatabaseCredsPath is the OpenBao path that issues the dynamic user of a
// target's mode: db/creds/<namespace>.access-session.<database>.<mode>, the
// role the binder of the target's database writes for the service account
// access-session (platform/secrets-lib, the template openova.dbBinder).
func DatabaseCredsPath(t *accessv1.AccessTarget, mode string) string {
	return "db/creds/" + t.Namespace + ".access-session." + t.Spec.Database.Database + "." + mode
}

// Validate wants the database block: the engine postgresql or none, a cluster
// that is a DNS label of at most 50 characters, a database name of the
// binder's form, one or two distinct modes of ro and rw, at most one tool of
// psql and desktop; and a policy whose
// longest window is at most DatabaseMaxDuration, since a session's database
// user lives under a login to OpenBao of at most 55 minutes.
func (database) Validate(t *accessv1.AccessTarget) field.ErrorList {
	at := field.NewPath("spec", "database")
	d := t.Spec.Database
	if d == nil {
		return field.ErrorList{field.Required(at, "a target of kind database names its cluster, database and modes")}
	}
	var errs field.ErrorList
	if d.Engine != "" && d.Engine != accessv1.EnginePostgreSQL {
		errs = append(errs, field.NotSupported(at.Child("engine"), d.Engine, []string{accessv1.EnginePostgreSQL}))
	}
	if len(d.Cluster) > maxDatabaseName || len(validation.IsDNS1123Label(d.Cluster)) > 0 {
		errs = append(errs, field.Invalid(at.Child("cluster"), d.Cluster, "the cluster is a DNS label of at most 50 characters"))
	}
	if len(d.Database) > maxDatabaseName || !databaseName.MatchString(d.Database) {
		errs = append(errs, field.Invalid(at.Child("database"), d.Database, "the database is a lower-case name of at most 50 characters: letters, digits and _"))
	}
	switch n := len(d.Modes); {
	case n == 0:
		errs = append(errs, field.Required(at.Child("modes"), "a target of kind database names at least one mode"))
	case n > maxModes:
		errs = append(errs, field.TooMany(at.Child("modes"), n, maxModes))
	}
	for i, m := range d.Modes {
		switch {
		case m != accessv1.ModeReadOnly && m != accessv1.ModeReadWrite:
			errs = append(errs, field.NotSupported(at.Child("modes").Index(i), m, []string{accessv1.ModeReadOnly, accessv1.ModeReadWrite}))
		case slices.Contains(d.Modes[:i], m):
			errs = append(errs, field.Duplicate(at.Child("modes").Index(i), m))
		}
	}
	if n := len(d.Tools); n > 1 {
		errs = append(errs, field.TooMany(at.Child("tools"), n, 1))
	}
	for i, tool := range d.Tools {
		if tool != accessv1.ToolPsql && tool != accessv1.ToolDesktop {
			errs = append(errs, field.NotSupported(at.Child("tools").Index(i), tool, []string{accessv1.ToolPsql, accessv1.ToolDesktop}))
		}
	}
	maxAt := field.NewPath("spec", "policy", "maxDuration")
	switch longest, err := t.MaxDuration(); {
	case err != nil:
		errs = append(errs, field.Invalid(maxAt, t.Spec.Policy.MaxDuration, err.Error()))
	case longest > accessv1.DatabaseMaxDuration:
		errs = append(errs, field.Invalid(maxAt, longest.String(), "a target of kind database allows a window of at most 55m"))
	}
	return errs
}

// Plan runs the session pod in the target's namespace, under the login role
// access-session-db (55 minutes at most, the longest life of the database
// user; the close revokes the login and the user with it), with two more
// containers. db-proxy reads the dynamic user of the session's mode from the
// mount, db-username and db-password of one read of DatabaseCredsPath, and
// holds it in a connection pooler on the loopback that sends to the cluster's
// service <cluster>-rw over TLS. tool is psql's image with no shell; it waits,
// and guacd runs psql in it through the exec proxy with a client certificate
// of pki/issue/access-exec-self, whose URI name opens that container of this
// pod alone. The pod may send to the cluster's pods on 5432 and to the exec
// proxy on its TLS port.
//
// With the tool desktop (ACC-213) tool is instead the desktop image, which
// mounts tmp alone: pgweb, preconfigured for the proxy's user with no
// password, in Chromium on Xvnc, which guacd shows over VNC on the loopback.
// The pod then needs no exec certificate and sends to the cluster alone.
func (k database) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, _ HostPod, env Env) (Plan, error) {
	if errs := k.Validate(t); len(errs) > 0 {
		return Plan{}, fmt.Errorf("target %s/%s: %w", t.Namespace, t.Name, errs.ToAggregate())
	}
	d := t.Spec.Database
	if !d.Allows(s.Spec.Account) {
		return Plan{}, fmt.Errorf("target %s/%s: account %q is not one of its modes %s", t.Namespace, t.Name, s.Spec.Account, strings.Join(d.Modes, ", "))
	}
	desktop := d.Tool() == accessv1.ToolDesktop
	if desktop {
		if env.Images["dbProxy"] == "" || env.Images["toolDbDesktop"] == "" {
			return Plan{}, errors.New("the images of the database proxy and of the desktop client are not set (ACCESS_IMAGE_DB_PROXY, ACCESS_IMAGE_TOOL_DB_DESKTOP)")
		}
	} else {
		if err := publicCertificate(env.ProxyCA); err != nil {
			return Plan{}, fmt.Errorf("the exec proxy's authority: %w", err)
		}
		if env.Images["dbProxy"] == "" || env.Images["toolPsql"] == "" {
			return Plan{}, errors.New("the images of the database proxy and of psql are not set (ACCESS_IMAGE_DB_PROXY, ACCESS_IMAGE_TOOL_PSQL)")
		}
	}
	creds := DatabaseCredsPath(t, s.Spec.Account)
	args := map[string]string{"common_name": "session-" + string(s.UID), "ttl": "5m",
		"uri_sans": "urn:openova:access:exec:" + t.Namespace + ":" + Name(s) + ":tool"}
	objects := []Object{
		{Name: "db-username", Path: creds, Method: "GET", Key: "username"},
		{Name: "db-password", Path: creds, Method: "GET", Key: "password"},
		// The accessor of the pod's own token, which the agent reports and the
		// controller revokes at the close, the user's lease with it (ACC-132).
		{Name: "db-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"},
	}
	if !desktop {
		for _, f := range [][2]string{{"exec-cert", "certificate"}, {"exec-key", "private_key"}} {
			objects = append(objects, Object{Name: f[0], Path: "pki/issue/access-exec-self", Method: "PUT", Key: f[1], Args: args})
		}
	}
	res := func(cpu, mem, limit string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}}
	}
	vars := func(pairs ...string) []corev1.EnvVar {
		out := []corev1.EnvVar{}
		for i := 0; i+1 < len(pairs); i += 2 {
			out = append(out, corev1.EnvVar{Name: pairs[i], Value: pairs[i+1]})
		}
		return out
	}
	extra := []corev1.Container{
		{Name: "db-proxy", Image: env.Images["dbProxy"], Command: []string{"/usr/bin/db-proxy"},
			Args:      []string{"-host", d.Cluster + "-rw." + t.Namespace + ".svc", "-database", d.Database, "-creds", MountDir},
			Resources: res("10m", "16Mi", "64Mi"),
			VolumeMounts: []corev1.VolumeMount{{Name: "creds", MountPath: MountDir, ReadOnly: true},
				{Name: "tmp", MountPath: "/tmp"}}},
		// No pager, no history, no start-up file: psql would start a pager
		// through /bin/sh, which the image does not have, and writes nothing.
		{Name: "tool", Image: env.Images["toolPsql"], Command: []string{"/usr/bin/hold"},
			Env: vars("PGHOST", "127.0.0.1", "PGPORT", proxyPort, "PGUSER", proxyUser, "PGDATABASE", d.Database, "PGSSLMODE", "disable",
				"PGAPPNAME", Name(s), "PGCONNECT_TIMEOUT", "10", "PSQL_PAGER", "", "PSQL_HISTORY", "/dev/null", "PSQLRC", "/dev/null",
				"HOME", "/nonexistent", "TERM", "linux"),
			Resources: res("10m", "32Mi", "256Mi")},
	}
	if desktop {
		extra[1] = desktopTool(env.Images["toolDbDesktop"], d.Database, Name(s), res("100m", "256Mi", "1Gi"))
		return Plan{
			PodNamespace: t.Namespace,
			RoleName:     DatabaseRole,
			Objects:      objects,
			Protocol:     "vnc",
			Params:       map[string]string{"hostname": "127.0.0.1", "port": "5900"},
			ParamFiles:   map[string]string{},
			Extra:        extra,
			Egress:       []EgressRule{Rule(t.Namespace, "cnpg.io/cluster", d.Cluster, "5432")},
		}, nil
	}
	return Plan{
		PodNamespace: t.Namespace,
		RoleName:     DatabaseRole,
		Objects:      objects,
		Protocol:     "kubernetes",
		Params: map[string]string{"hostname": env.ProxyHost, "port": strconv.Itoa(env.ProxyPort), "use-ssl": "true", "ca-cert": env.ProxyCA,
			"namespace": t.Namespace, "pod": Name(s), "container": "tool", "exec-command": "/usr/bin/psql"},
		ParamFiles: map[string]string{"client-cert": "exec-cert", "client-key": "exec-key"},
		Terminal:   true,
		Extra:      extra,
		Egress: []EgressRule{
			Rule(t.Namespace, "cnpg.io/cluster", d.Cluster, "5432"),
			Rule("catalyst-system", "app.kubernetes.io/instance", "k8s-ws-proxy", strconv.Itoa(env.ProxyPort)),
		},
	}, nil
}

// desktopTool is the container tool of the desktop: xinit starts Xvnc, then
// access-db-desktop, which starts pgweb on the loopback, waits until it
// serves, starts the browser launcher with Chromium on pgweb's page and holds
// the tool's port for the agent (dbproxy.ToolPort). pgweb connects to the
// proxy as proxyUser with no password, retrying while the proxy starts, and
// keeps that one connection (--lock-session). Chromium resolves no name and
// sends everything but pgweb's port to a dead proxy; the image's policy allows
// pgweb's page alone. The container mounts tmp alone, never creds.
func desktopTool(image, db, app string, res corev1.ResourceRequirements) corev1.Container {
	page := "127.0.0.1:" + desktopPort
	args := []string{desktopSupervise, "-serve=" + page, desktopClient,
		"--url=postgres://" + proxyUser + "@127.0.0.1:" + proxyPort + "/" + db + "?sslmode=disable&application_name=" + app,
		"--bind=127.0.0.1", "--listen=" + desktopPort, "--skip-open", "--lock-session", "--no-ssh",
		"--open-retry=50", "--open-retry-delay=1",
		":::", webLauncher, "-policy=" + desktopPolicy, "-managed=/tmp/policies", "/usr/lib/chromium/chromium",
		"--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-quic", "--disable-background-networking",
		"--kiosk", "--no-first-run", "--no-default-browser-check",
		"--window-position=0,0", "--window-size=" + webWidth + "," + webHeight,
		"--user-data-dir=/tmp/browser", "--disk-cache-size=67108864",
		"--host-resolver-rules=MAP * ~NOTFOUND",
		"--proxy-server=http://127.0.0.1:9", "--proxy-bypass-list=<-loopback>;" + page,
		"http://" + page + "/",
		"--", "/usr/bin/Xvnc", ":0", "-rfbport", "5900", "-localhost", "-SecurityTypes", "None", "-nolisten", "tcp",
		"-geometry", webWidth + "x" + webHeight, "-depth", "24"}
	return corev1.Container{Name: "tool", Image: image, Command: []string{"/usr/bin/xinit"}, Args: args,
		Env:          []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}, {Name: "XDG_CACHE_HOME", Value: "/tmp/.cache"}},
		Resources:    res,
		VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}}
}
