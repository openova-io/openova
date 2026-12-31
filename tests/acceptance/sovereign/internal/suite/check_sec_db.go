package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SEC-G13, the database engine of OpenBao (SEC-290, variant C of spike
// SEC-280). The proof Application is a WordPress (bp-wordpress-tenant) that
// the check installs itself through the helper of a test Organization
// (Organization gate-sec-g13, plan m, the Application sec-g13-wp singleton in
// the first region), with one dynamic role in its values: service account
// sec-g13-reader of the Organization's namespace, database wordpress, mode ro,
// ttl 2m. In that region it records:
//
//  1. the Organization and the Application are Ready;
//  2. a static-role password read from the mounted file works: the
//     SecretProviderClass of the WordPress pod reads object db-password at
//     db/static-creds/<namespace>.<the pod's service account>.<database>, and
//     the content of that file opens a session as the pod's database user
//     (WORDPRESS_DB_USER), whose current role is the Cluster's database owner;
//  3. a dynamic user works: a token of sec-g13-reader (audience openbao, role
//     workload) reads db/creds/<namespace>.sec-g13-reader.<database>.ro, and
//     that user opens a session whose current role is <database>_ro and reads
//     a table of the Application. The token that read it is not revoked: the
//     store ends the lease of a user, and drops the user, with its token;
//  4. a token of sec-g13-other gets 403 on that path, and the 403 is a
//     refusal of that path: the same login and read with sec-g13-reader's
//     token passed in step 3;
//  5. the management role openbao_dbadmin is not a superuser and cannot read
//     that table: has_table_privilege is false, and a session of the
//     superuser that takes its role (SET ROLE) is refused the read;
//  6. no Secret of the namespace holds the password of a role that can log
//     in: no Secret value contains the static or the dynamic password, and no
//     Secret value of at most 128 printable characters opens a session as any
//     role that pg_roles lists with rolcanlogin;
//  7. the dynamic user is gone from pg_roles after its lifetime: at most its
//     ttl and three minutes after it was read. The token of step 3 lives for
//     15 minutes (role workload, platform/openbao/chart), so what ends the
//     user in that time is its own lease;
//  8. the static-role password changes at rotation: the check rotates the
//     static role as the binder's identity (the service account of Job
//     openbao-db-bind-<hash>, role db-binder), the mounted file changes
//     within the CSI driver's poll interval (rotationPollInterval 3600s,
//     platform/secrets-store-csi/chart/values.yaml) and five minutes, the new
//     content opens a session and the old one is refused.
//
// Then it removes the Organization, also when a step failed. The sessions run
// inside the Cluster's primary instance (container postgres), over TCP with a
// password or over the local socket as the superuser; the OpenBao calls run
// in an OpenBao server pod, as for SEC-G08. Every script goes on standard
// input; no password or token is an argument or a line of the evidence.
const secDBID = "SEC-G13"

const (
	secDBOrg       = "gate-sec-g13"
	secDBApp       = "sec-g13-wp"
	secDBReader    = "sec-g13-reader"
	secDBOther     = "sec-g13-other"
	secDBMode      = "ro"
	secDBTTL       = 2 * time.Minute
	secDBMgmt      = "openbao_dbadmin"
	secDBMaxValue  = 128
	secDBStatic    = "db/static-creds/"
	secDBBinderApp = "openbao-db-binder"
)

// secDBWaits are the longest waits of the check and the pause between two reads.
type secDBWaits struct{ rotation, gone, every time.Duration }

var secDBDefaultWaits = secDBWaits{rotation: 65 * time.Minute, gone: secDBTTL + 3*time.Minute, every: 15 * time.Second}

// secDBBaoScript runs in an OpenBao server pod as `sh -s`, after the
// assignments jwt, role, op and path. op read prints the user and password of
// a read of path (a db/creds/ lease) for the check to use, never for the
// evidence; op rotate writes path. It prints name=value words.
//
// The token of a read that gave a user is left to end by its own time: OpenBao
// revokes the leases of a token with the token, which drops the user before
// the check could log in as it. Every other token is revoked at once.
const secDBBaoScript = `token=$(bao write -field=token auth/kubernetes/login role="$role" jwt="$jwt" 2>/dev/null) || token=""
if [ -z "$token" ]; then
	echo login=failed
	exit 0
fi
echo login=ok
export BAO_TOKEN="$token"
case "$op" in
read)
	if out=$(bao read -format=json "$path" 2>&1); then
		echo result=ok
		printf '%s\n' "$out" | sed -n -e 's/^ *"username": *"\([^"]*\)".*/username=\1/p' -e 's/^ *"password": *"\([^"]*\)".*/password=\1/p'
		exit 0
	else
		case "$out" in *"Code: 403"*) echo result=denied ;; *) echo result=error ;; esac
	fi ;;
rotate)
	if out=$(bao write -f "$path" 2>&1); then echo result=ok; else case "$out" in *"Code: 403"*) echo result=denied ;; *) echo result=error ;; esac; fi ;;
esac
if bao token revoke -self >/dev/null 2>&1; then echo revoked=yes; else echo revoked=no; fi
`

// secDBPsqlScript runs in the primary instance as `sh -s`, after the
// assignments op, db and sql (and for op login: user and pass; for op logins:
// values, one "<index> <base64 value>" per line). It prints name=value words:
// login (ok, refused or error) and answer (the one-line answer of sql, its
// spaces made _); for op super, the superuser's run of sql over the local
// socket: result (ok, denied or error) and answer; for op logins, the roles
// that pg_roles lists with rolcanlogin and opens=<index>:<role> for each
// value that opens a session as a role.
const secDBPsqlScript = `export LC_ALL=C
one() { tr -d '\r' | head -n 1 | tr ' ' '_'; }
case "$op" in
login)
	if out=$(PGPASSWORD="$pass" PGCONNECT_TIMEOUT=10 psql -X -t -A -v ON_ERROR_STOP=1 "host=127.0.0.1 port=5432 dbname=$db user=$user sslmode=require" -c "$sql" 2>&1); then
		echo login=ok
		echo "answer=$(printf '%s\n' "$out" | one)"
	else
		case "$out" in *"password authentication failed"*) echo login=refused ;; *) echo login=error ;; esac
	fi ;;
super)
	if out=$(psql -X -t -A -v ON_ERROR_STOP=1 -U postgres -d "$db" -c "$sql" 2>&1); then
		echo result=ok
		echo "answer=$(printf '%s\n' "$out" | one)"
	else
		case "$out" in *"permission denied"*) echo result=denied ;; *) echo result=error ;; esac
	fi ;;
logins)
	roles=$(psql -X -t -A -v ON_ERROR_STOP=1 -U postgres -d postgres -c "SELECT rolname FROM pg_catalog.pg_roles WHERE rolcanlogin ORDER BY 1") || { echo logins=error; exit 0; }
	echo "roles=$(printf '%s\n' "$roles" | grep -c .)"
	for r in $roles; do echo "role=$r"; done
	printf '%s\n' "$values" | while read -r i v; do
		[ -n "$i" ] || continue
		p=$(printf '%s' "$v" | base64 -d)
		for r in $roles; do
			if PGPASSWORD="$p" PGCONNECT_TIMEOUT=5 psql -X -t -A "host=127.0.0.1 port=5432 dbname=postgres user=$r sslmode=require" -c "SELECT 1" >/dev/null 2>&1; then
				echo "opens=$i:$r"
			fi
			echo "tried=$i:$r"
		done
	done
	echo logins=done ;;
esac
`

type secDBCheck struct {
	kubectl kubectlFunc
	ensure  func(ctx context.Context, cc *CheckContext, slug string) error
	install func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any) error
	remove  func(ctx context.Context, cc *CheckContext, slug string) error
	waits   secDBWaits
}

func init() {
	RegisterCheck(secDBCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, install: InstallBlueprint, remove: RemoveOrganization, waits: secDBDefaultWaits})
}

func (secDBCheck) ID() string { return secDBID }

// secDBValues are the values the check installs the Application with.
func secDBValues() map[string]any {
	return map[string]any{"databaseCredentials": map[string]any{"dynamic": []any{map[string]any{
		"serviceAccount": secDBReader, "database": "wordpress", "mode": secDBMode,
		"ttl": strconv.Itoa(int(secDBTTL/time.Minute)) + "m"}}}}
}

// secDBState is what the steps learn and hand on. The passwords stay here.
type secDBState struct {
	ns, cluster, owner, database, user, primary, file, static, table string
	pod                                                              secAppPod
	rels                                                             []string
	staticPass, dynUser, dynPass                                     string
	dynAt                                                            time.Time
}

func (c secDBCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, secDBID, n, name, fn)
	}
	st := &secDBState{}
	tried := false
	ready := step("an Application "+secDBApp+" of "+secAppBlueprint+" with a dynamic role for "+secDBReader+" is Ready in Organization "+secDBOrg+", singleton in region "+region.ID, func(ev Evidence) error {
		ev["organization"], ev["application"], ev["blueprint"], ev["region"], ev["values"] = secDBOrg, secDBApp, secAppBlueprint, region.ID, secDBValues()
		tried = true
		if err := c.ensure(ctx, cc, secDBOrg); err != nil {
			return err
		}
		return c.install(ctx, cc, secDBOrg, secAppBlueprint, secDBApp, secDBValues())
	})
	static := ready && step("the static-role password read from the mounted file opens a session as the pod's database user, whose current role is the owner", func(ev Evidence) error {
		if err := c.find(ctx, region, st, ev); err != nil {
			return err
		}
		pass, err := c.readFile(ctx, region, st)
		if err != nil {
			return err
		}
		st.staticPass = pass
		ev["file_bytes"] = len(pass)
		v, err := c.psql(ctx, region, st, ev, "login", st.database, "SELECT session_user || '/' || current_user", st.user, pass)
		if err != nil {
			return err
		}
		want := st.user + "/" + st.owner
		if v.one("login") != "ok" || v.one("answer") != want {
			return fmt.Errorf("the mounted password as %s: login %q, answer %q; want ok and %s", st.user, v.one("login"), v.one("answer"), want)
		}
		return nil
	})
	dynPath := ""
	dynamic := static && step("a dynamic user read with a token of "+secDBReader+" opens a session as "+"<database>_"+secDBMode+" and reads a table of the Application", func(ev Evidence) error {
		dynPath = "db/creds/" + st.ns + "." + secDBReader + "." + st.database + "." + secDBMode
		if err := c.serviceAccounts(ctx, region, st.ns); err != nil {
			return err
		}
		v, err := c.bao(ctx, region, ev, st.ns, secDBReader, "workload", "read", dynPath)
		if err != nil {
			return err
		}
		if v.one("result") != "ok" || v.one("username") == "" || v.one("password") == "" {
			return fmt.Errorf("the read of %s as %s/%s gave %q with a user of %d and a password of %d characters", dynPath, st.ns, secDBReader, v.one("result"), len(v.one("username")), len(v.one("password")))
		}
		st.dynUser, st.dynPass, st.dynAt = v.one("username"), v.one("password"), time.Now()
		ev["dynamic_user"] = st.dynUser
		if err := c.findTable(ctx, region, st, ev); err != nil {
			return err
		}
		group := st.database + "_" + secDBMode
		lv, err := c.psql(ctx, region, st, ev, "login", st.database, "SELECT session_user || '/' || current_user || '/' || (SELECT count(*) FROM public."+st.table+")", st.dynUser, st.dynPass)
		if err != nil {
			return err
		}
		ans := strings.SplitN(lv.one("answer"), "/", 3)
		if lv.one("login") != "ok" || len(ans) != 3 || ans[0] != st.dynUser || ans[1] != group {
			return fmt.Errorf("the dynamic user %s: login %q, answer %q; want ok, %s/%s/<rows of %s>", st.dynUser, lv.one("login"), lv.one("answer"), st.dynUser, group, st.table)
		}
		return nil
	})
	if dynamic {
		step("a token of "+secDBOther+" gets 403 on the dynamic role's path", func(ev Evidence) error {
			v, err := c.bao(ctx, region, ev, st.ns, secDBOther, "workload", "read", dynPath)
			if err != nil {
				return err
			}
			if v.one("result") != "denied" || v.one("username") != "" {
				return fmt.Errorf("the read of %s as %s/%s gave %q, not 403", dynPath, st.ns, secDBOther, v.one("result"))
			}
			return nil
		})
		step("the management role "+secDBMgmt+" is not a superuser and cannot read a table of the Application", func(ev Evidence) error {
			return c.management(ctx, region, st, ev)
		})
	}
	if static {
		step("no Secret of the namespace holds the password of a role that can log in", func(ev Evidence) error {
			return c.noSecret(ctx, region, st, ev)
		})
	}
	if dynamic {
		step("the dynamic user is gone from pg_roles after its lifetime of "+secDBTTL.String(), func(ev Evidence) error {
			ev["dynamic_user"], ev["ttl"] = st.dynUser, secDBTTL.String()
			last, err := poll(ctx, time.Until(st.dynAt.Add(c.waits.gone)), c.waits.every, func() (bool, string, error) {
				v, err := c.psql(ctx, region, st, Evidence{}, "super", "postgres", "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = '"+st.dynUser+"'", "", "")
				if err != nil {
					return false, "", err
				}
				return v.one("result") == "ok" && v.one("answer") == "0", "rows " + v.one("answer"), nil
			})
			ev["last"] = last
			return err
		})
	}
	if static {
		step("the static-role password changes at rotation: the mounted file takes the new password, which opens a session, and the old one is refused", func(ev Evidence) error {
			return c.rotation(ctx, region, st, ev)
		})
	}
	if tried {
		step("the Organization "+secDBOrg+" is removed", func(ev Evidence) error {
			ev["organization"] = secDBOrg
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			defer cancel()
			return c.remove(cleanup, cc, secDBOrg)
		})
	}
	return nil
}

// find reads the Application's release and WordPress pod, its class's static
// path, its database user, the release's CNPG Cluster and its primary instance.
func (c secDBCheck) find(ctx context.Context, region kube.Region, st *secDBState, ev Evidence) error {
	a := &secAppState{files: map[string]string{}, paths: map[string]string{}}
	if err := (secAppCheck{kubectl: c.kubectl}).findPods(ctx, region, secDBOrg, secDBApp, a, ev); err != nil {
		return err
	}
	if err := (secAppCheck{kubectl: c.kubectl}).mounts(ctx, region, a, ev); err != nil {
		return err
	}
	st.ns, st.rels, st.pod = a.ns, a.rels, a.pods[0]
	st.file = a.files[st.pod.Metadata.Name]
	st.static = strings.TrimPrefix(a.paths[st.pod.Metadata.Name], secDBStatic)
	for _, e := range st.pod.container(secAppWP).Env {
		if e.Name == "WORDPRESS_DB_USER" {
			st.user = e.Value
		}
	}
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "clusters.postgresql.cnpg.io", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Bootstrap struct {
					InitDB *struct{ Owner, Database string } `json:"initdb"`
				} `json:"bootstrap"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the CNPG Clusters of namespace %s are not JSON: %v", st.ns, err)
	}
	for _, cl := range list.Items {
		if slices.Contains(st.rels, cl.Metadata.Labels["app.kubernetes.io/instance"]) && cl.Spec.Bootstrap.InitDB != nil {
			if st.cluster != "" {
				return fmt.Errorf("the releases %v have the CNPG Clusters %s and %s", st.rels, st.cluster, cl.Metadata.Name)
			}
			st.cluster, st.owner, st.database = cl.Metadata.Name, cl.Spec.Bootstrap.InitDB.Owner, cl.Spec.Bootstrap.InitDB.Database
		}
	}
	ev["cluster"], ev["owner"], ev["database"], ev["user"], ev["static_role"] = st.cluster, st.owner, st.database, st.user, st.static
	want := st.ns + "." + st.pod.Spec.ServiceAccountName + "." + st.database
	switch {
	case st.cluster == "" || !secDBName.MatchString(st.owner) || !secDBName.MatchString(st.database):
		return fmt.Errorf("the releases %v have no CNPG Cluster with an initdb owner and database", st.rels)
	case !secDBName.MatchString(st.user) || st.user == st.owner:
		return fmt.Errorf("the WordPress container logs in as %q: not a role of its own beside the owner %s", st.user, st.owner)
	case st.static != want:
		return fmt.Errorf("the class of pod %s reads %q, not %s%s", st.pod.Metadata.Name, a.paths[st.pod.Metadata.Name], secDBStatic, want)
	}
	out, err = c.kubectl(region, ctx, nil, "-n", st.ns, "get", "pods", "-l", "cnpg.io/cluster="+st.cluster+",cnpg.io/instanceRole=primary",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return err
	}
	pods := strings.Fields(string(out))
	if len(pods) != 1 {
		return fmt.Errorf("the Cluster %s has %d running primary instances (%v), want 1", st.cluster, len(pods), pods)
	}
	st.primary = pods[0]
	ev["primary"] = st.primary
	return nil
}

// secDBName is a role, database or table name the check puts into SQL.
var secDBName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// readFile is the content of the mounted file of the WordPress pod.
func (c secDBCheck) readFile(ctx context.Context, region kube.Region, st *secDBState) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "exec", st.pod.Metadata.Name, "-c", secAppWP, "--", "cat", st.file)
	if err != nil {
		return "", err
	}
	pass := strings.TrimRight(string(out), "\r\n")
	if pass == "" {
		return "", fmt.Errorf("the mounted file %s of pod %s is empty: nothing was measured", st.file, st.pod.Metadata.Name)
	}
	return pass, nil
}

// psql runs secDBPsqlScript in the primary instance. The password, if any,
// travels only on standard input.
func (c secDBCheck) psql(ctx context.Context, region kube.Region, st *secDBState, ev Evidence, op, db, sql, user, pass string) (probeValues, error) {
	script := "op=" + op + "\ndb=" + shellQuote(db) + "\nsql=" + shellQuote(sql) + "\nuser=" + shellQuote(user) + "\npass=" + shellQuote(pass) + "\n" + secDBPsqlScript
	out, err := c.kubectl(region, ctx, strings.NewReader(script), "-n", st.ns, "exec", "-i", st.primary, "-c", "postgres", "--", "sh", "-s")
	if err != nil {
		return nil, err
	}
	v := parseProbe(out)
	ev[op+"_login"], ev[op+"_result"] = v.one("login"), v.one("result")
	return v, nil
}

// serviceAccounts creates the reader's and the other service account in the namespace.
func (c secDBCheck) serviceAccounts(ctx context.Context, region kube.Region, ns string) error {
	for _, sa := range []string{secDBReader, secDBOther} {
		if _, err := c.kubectl(region, ctx, nil, "-n", ns, "create", "serviceaccount", sa); err != nil {
			return err
		}
	}
	return nil
}

// bao runs secDBBaoScript in an OpenBao server pod with a 10-minute token of
// ns/sa for audience openbao.
func (c secDBCheck) bao(ctx context.Context, region kube.Region, ev Evidence, ns, sa, role, op, path string) (probeValues, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", secScopeBaoNS, "get", "pods", "-l", secScopeBaoPods,
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, err
	}
	pods := strings.Fields(string(out))
	if len(pods) == 0 {
		return nil, fmt.Errorf("no running OpenBao server pod in namespace %s", secScopeBaoNS)
	}
	out, err = c.kubectl(region, ctx, nil, "-n", ns, "create", "token", sa, "--duration=10m", "--audience=openbao")
	if err != nil {
		return nil, err
	}
	jwt := strings.TrimSpace(string(out))
	if strings.Count(jwt, ".") != 2 {
		return nil, fmt.Errorf("the API server returned no token for %s/%s", ns, sa)
	}
	script := "jwt=" + shellQuote(jwt) + "\nrole=" + shellQuote(role) + "\nop=" + op + "\npath=" + shellQuote(path) + "\n" + secDBBaoScript
	out, err = c.kubectl(region, ctx, strings.NewReader(secBaoEnv+script), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
	if err != nil {
		return nil, err
	}
	v := parseProbe(out)
	ev["identity"], ev["role"], ev["op"], ev["path"], ev["login"], ev["result"] = ns+"/"+sa, role, op, path, v.one("login"), v.one("result")
	if v.one("login") != "ok" {
		return nil, fmt.Errorf("the token of %s/%s could not log in to OpenBao with role %s", ns, sa, role)
	}
	return v, nil
}

// findTable is the first table of schema public of the database, as the superuser sees it.
func (c secDBCheck) findTable(ctx context.Context, region kube.Region, st *secDBState, ev Evidence) error {
	v, err := c.psql(ctx, region, st, Evidence{}, "super", st.database, "SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname = 'public' ORDER BY tablename LIMIT 1", "", "")
	if err != nil {
		return err
	}
	st.table = v.one("answer")
	ev["table"] = st.table
	if v.one("result") != "ok" || !secDBName.MatchString(st.table) {
		return fmt.Errorf("database %s has no table in schema public (%q, %q): nothing to read", st.database, v.one("result"), st.table)
	}
	return nil
}

// management asks the server about the management role, as the superuser.
func (c secDBCheck) management(ctx context.Context, region kube.Region, st *secDBState, ev Evidence) error {
	v, err := c.psql(ctx, region, st, Evidence{}, "super", st.database, "SELECT rolsuper::text || '/' || pg_catalog.has_table_privilege('"+secDBMgmt+"', 'public."+st.table+"', 'SELECT')::text FROM pg_catalog.pg_roles WHERE rolname = '"+secDBMgmt+"'", "", "")
	if err != nil {
		return err
	}
	ev["superuser_and_select"] = v.one("answer")
	if v.one("result") != "ok" || v.one("answer") != "false/false" {
		return fmt.Errorf("role %s: superuser/select on public.%s is %q (%s), want false/false", secDBMgmt, st.table, v.one("answer"), v.one("result"))
	}
	r, err := c.psql(ctx, region, st, Evidence{}, "super", st.database, "SET ROLE "+secDBMgmt+"; SELECT count(*) FROM public."+st.table, "", "")
	if err != nil {
		return err
	}
	ev["read_as_management"] = r.one("result")
	if r.one("result") != "denied" {
		return fmt.Errorf("a session in the role of %s reading public.%s gave %q, not permission denied", secDBMgmt, st.table, r.one("result"))
	}
	return nil
}

// noSecret decodes every value of every Secret of the namespace: none may
// contain the static or the dynamic password, and none of at most
// secDBMaxValue printable characters may open a session as a login role.
func (c secDBCheck) noSecret(ctx context.Context, region kube.Region, st *secDBState, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "secrets", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the Secrets of namespace %s are not JSON: %v", st.ns, err)
	}
	known := map[string]string{"static": st.staticPass, "dynamic": st.dynPass}
	holders, names, lines := []string{}, []string{}, []string{}
	values := 0
	for _, s := range list.Items {
		keys := make([]string, 0, len(s.Data))
		for k := range s.Data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			raw, err := base64.StdEncoding.DecodeString(s.Data[k])
			if err != nil {
				return fmt.Errorf("the Secret %s key %s is not base64: %v", s.Metadata.Name, k, err)
			}
			values++
			for what, p := range known {
				if p != "" && strings.Contains(string(raw), p) {
					holders = append(holders, s.Metadata.Name+" key "+k+" holds the "+what+" password")
				}
			}
			if len(raw) > 0 && len(raw) <= secDBMaxValue && secDBPrintable(raw) {
				lines = append(lines, strconv.Itoa(len(names))+" "+base64.StdEncoding.EncodeToString(raw))
				names = append(names, s.Metadata.Name+" key "+k)
			}
		}
	}
	ev["secrets"], ev["values"], ev["tried_values"] = len(list.Items), values, len(names)
	if values == 0 {
		return fmt.Errorf("no Secret value was listed in namespace %s: nothing was measured", st.ns)
	}
	script := "op=logins\ndb=postgres\nsql=\nuser=\npass=\nvalues=" + shellQuote(strings.Join(lines, "\n")) + "\n" + secDBPsqlScript
	out, err = c.kubectl(region, ctx, strings.NewReader(script), "-n", st.ns, "exec", "-i", st.primary, "-c", "postgres", "--", "sh", "-s")
	if err != nil {
		return err
	}
	v := parseProbe(out)
	roles := v["role"]
	ev["login_roles"], ev["tried"] = roles, len(v["tried"])
	switch {
	case v.one("logins") != "done":
		return fmt.Errorf("the login roles could not be listed in %s", st.primary)
	case !slices.Contains(roles, st.user):
		return fmt.Errorf("the login roles %v do not list %s, the static role: nothing was measured", roles, st.user)
	case len(v["tried"]) != len(names)*len(roles):
		return fmt.Errorf("%d logins were tried, want %d (%d values, %d roles)", len(v["tried"]), len(names)*len(roles), len(names), len(roles))
	}
	for _, o := range v["opens"] {
		i, role, _ := strings.Cut(o, ":")
		if k, err := strconv.Atoi(i); err == nil && k >= 0 && k < len(names) {
			holders = append(holders, names[k]+" opens a session as "+role)
		} else {
			holders = append(holders, "value "+o+" opens a session")
		}
	}
	sort.Strings(holders)
	ev["holders"] = holders
	if len(holders) > 0 {
		return fmt.Errorf("%d Secret value(s) hold the password of a role that can log in: %s", len(holders), strings.Join(holders, "; "))
	}
	return nil
}

func secDBPrintable(b []byte) bool {
	for _, c := range b {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// rotation rotates the static role as the binder's identity and waits for
// the mounted file to take the new password.
func (c secDBCheck) rotation(ctx context.Context, region kube.Region, st *secDBState, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "jobs", "-l", "app.kubernetes.io/name="+secDBBinderApp, "-o", "json")
	if err != nil {
		return err
	}
	var jobs struct {
		Items []struct {
			Spec struct {
				Template struct {
					Spec struct {
						ServiceAccountName string `json:"serviceAccountName"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &jobs); err != nil {
		return fmt.Errorf("the binder Jobs of namespace %s are not JSON: %v", st.ns, err)
	}
	sas := []string{}
	for _, j := range jobs.Items {
		if sa := j.Spec.Template.Spec.ServiceAccountName; sa != "" && !slices.Contains(sas, sa) {
			sas = append(sas, sa)
		}
	}
	ev["binder_identities"] = sas
	if len(sas) != 1 {
		return fmt.Errorf("the Jobs labelled app.kubernetes.io/name=%s in %s run as %v, want one identity", secDBBinderApp, st.ns, sas)
	}
	old := st.staticPass
	v, err := c.bao(ctx, region, ev, st.ns, sas[0], "db-binder", "rotate", "db/rotate-role/"+st.static)
	if err != nil {
		return err
	}
	if v.one("result") != "ok" {
		return fmt.Errorf("the rotation of db/rotate-role/%s as %s/%s gave %q", st.static, st.ns, sas[0], v.one("result"))
	}
	start := time.Now()
	var next string
	last, err := poll(ctx, c.waits.rotation, c.waits.every, func() (bool, string, error) {
		p, err := c.readFile(ctx, region, st)
		if err != nil {
			return false, err.Error(), nil
		}
		next = p
		return p != old, "the mounted file still holds the old password", nil
	})
	ev["changed_after"] = time.Since(start).Round(time.Second).String()
	if err != nil {
		ev["last"] = last
		return fmt.Errorf("the mounted file of pod %s did not change after the rotation: %w", st.pod.Metadata.Name, err)
	}
	nv, err := c.psql(ctx, region, st, Evidence{}, "login", st.database, "SELECT session_user || '/' || current_user", st.user, next)
	if err != nil {
		return err
	}
	ov, err := c.psql(ctx, region, st, Evidence{}, "login", st.database, "SELECT session_user || '/' || current_user", st.user, old)
	if err != nil {
		return err
	}
	ev["new_login"], ev["old_login"] = nv.one("login"), ov.one("login")
	if nv.one("login") != "ok" || nv.one("answer") != st.user+"/"+st.owner || ov.one("login") != "refused" {
		return fmt.Errorf("after the rotation the new password gave %q (%q) and the old one %q; want ok (%s/%s) and refused", nv.one("login"), nv.one("answer"), ov.one("login"), st.user, st.owner)
	}
	st.staticPass = next
	return nil
}
