package main

// The provider side of contract postgres v1 for the in-cluster implementation (bp-postgres):
//
//	capability-probe bind   --context <c> --binding-path <p> --cluster <cnpg cluster> --namespace <ns>
//	                        --database <db> --role <role> --host <h> --port <n> --sslmode <m> --provider <p>
//	capability-probe remove --context <c> --binding-path <p> --cluster <cnpg cluster> --namespace <ns>
//	                        --database <db> --role <role>
//
// Both take --owner <role> when the login is not the owner of the database: a Context whose
// requirement names a service account is read through a login of its own, a member of the owner that
// acts as the owner from its first statement on. So two logins of one Context reach the same
// objects, and each has its own password and its own binding path
// (mounted/data/<ns>/sa/<service account>/binding-<alias>/e<n>).
//
// bind writes the contract keys of one capability Context to its binding path in OpenBao and sets
// the password of the Context's login role to match; remove takes the password off the role, ends
// its sessions and deletes the binding path (the database stays). Both log in to OpenBao with the
// Job's projected token (a write-only identity: create and update on the binding path's data, read
// and delete on its metadata, never a read of the keys) and reach the cluster's primary through the
// Kubernetes exec API with psql as the postgres superuser. The password is never printed, logged
// or sent to the database in clear: the role gets a SCRAM-SHA-256 verifier, and every session turns
// statement logging off first.
//
// Exit 0 with one line "POSTGRES-BINDING pass <context> <what was done>"; exit 1 with one line
// "POSTGRES-BINDING fail <context> <reason>".

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/websocket"
)

// markerGUC is the role setting that records which binding version (and which non-secret keys)
// the role's password belongs to. bind keeps a binding only when the role carries the marker of
// the binding's current version; any other state is rewritten, so a run that stopped half way or
// a second writer is healed by the next run.
const markerGUC = "catalyst.binding_version"

// logOff keeps every statement of a binder session out of the server's log and out of
// pg_stat_statements (settings a superuser may change for its own session; when the extension is
// not loaded the two last ones are inert placeholders).
const logOff = "SET log_statement = 'none'; SET log_min_duration_statement = -1; " +
	"SET log_min_error_statement = panic; SET pg_stat_statements.track = 'none'; " +
	"SET pg_stat_statements.track_utility = off;\n"

// bindPoll is the pause between two looks at a cluster that is not ready yet.
var bindPoll = 10 * time.Second

var (
	sqlIdent    = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	contextID   = regexp.MustCompile(`^[a-z0-9][-a-z0-9_./]{0,252}$`)
	vaultSegs   = regexp.MustCompile(`^[a-z0-9][-a-z0-9_]{0,62}(/[a-z0-9][-a-z0-9_]{0,62}){0,3}$`)
	reservedDBs = map[string]bool{"postgres": true, "template0": true, "template1": true}
)

type bindConfig struct {
	verb, context, path, cluster, namespace, database, role, owner string
	host, port, sslmode, provider                                  string
	baoAddr, baoCAFile, baoAuthPath, baoRole, baoJWTFile           string
	kubeAPI, kubeTokenFile, kubeCAFile                             string
	wait                                                           time.Duration
}

// errNotReady is a state the cluster leaves by itself (the primary is starting, CloudNativePG
// has not created the role or the database yet); the binder waits for it.
type errNotReady struct{ reason string }

func (e errNotReady) Error() string { return e.reason }

func runBinding(ctx context.Context, verb string, args []string, out io.Writer) int {
	c := bindConfig{verb: verb}
	fs := flag.NewFlagSet("capability-probe "+verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.context, "context", "", "the capability Context, <namespace>/<name>/<alias>")
	fs.StringVar(&c.path, "binding-path", "", "the binding path in OpenBao, mounted/data/<namespace>/shared/binding-<alias>/e<n> or mounted/data/<namespace>/sa/<service account>/binding-<alias>/e<n>")
	fs.StringVar(&c.cluster, "cluster", "", "the CloudNativePG Cluster")
	fs.StringVar(&c.namespace, "namespace", "", "the namespace of the Cluster and of the consumer")
	fs.StringVar(&c.database, "database", "", "the Context's database")
	fs.StringVar(&c.role, "role", "", "the Context's login role")
	fs.StringVar(&c.owner, "owner", "", "the role that owns the database; empty: the login role itself")
	fs.StringVar(&c.host, "host", "", "key host")
	fs.StringVar(&c.port, "port", "5432", "key port")
	fs.StringVar(&c.sslmode, "sslmode", "require", "key sslmode")
	fs.StringVar(&c.provider, "provider", "", "key provider")
	fs.StringVar(&c.baoAddr, "openbao-addr", "", "OpenBao address")
	fs.StringVar(&c.baoCAFile, "openbao-ca-file", "", "CA of OpenBao's TLS listener; empty: the system's roots")
	fs.StringVar(&c.baoAuthPath, "openbao-auth-path", "kubernetes", "OpenBao Kubernetes auth mount")
	fs.StringVar(&c.baoRole, "openbao-role", "", "OpenBao role of the Job")
	fs.StringVar(&c.baoJWTFile, "openbao-jwt-file", "/var/run/secrets/openbao/token", "projected token for OpenBao")
	fs.StringVar(&c.kubeAPI, "kube-api", defaultKubeAPI(), "Kubernetes API")
	fs.StringVar(&c.kubeTokenFile, "kube-token-file", "/var/run/secrets/kube/token", "projected token for the Kubernetes API")
	fs.StringVar(&c.kubeCAFile, "kube-ca-file", "/var/run/secrets/kube/ca.crt", "CA of the Kubernetes API")
	fs.DurationVar(&c.wait, "wait", 8*time.Minute, "how long to wait for the primary, the role and the database")
	if err := fs.Parse(args); err != nil {
		return bindFail(out, "-", "usage: "+err.Error())
	}
	if fs.NArg() > 0 {
		return bindFail(out, "-", "usage: unexpected argument "+fs.Arg(0))
	}
	if c.owner == "" {
		c.owner = c.role
	}
	label := c.context
	if !contextID.MatchString(label) {
		label = "-"
	}
	data, err := c.check()
	if err != nil {
		return bindFail(out, label, "usage: "+err.Error())
	}
	var done string
	if verb == "bind" {
		done, err = bind(ctx, c, data)
	} else {
		done, err = remove(ctx, c)
	}
	if err != nil {
		// The password is made in bind and never enters an error: OpenBao's errors do not echo the
		// data written, and psql is only ever sent the verifier, which psqlErrors blanks.
		return bindFail(out, label, err.Error())
	}
	_, _ = fmt.Fprintf(out, "POSTGRES-BINDING pass %s %s\n", label, done)
	return 0
}

func bindFail(out io.Writer, label, reason string) int {
	_, _ = fmt.Fprintf(out, "POSTGRES-BINDING fail %s %s\n", label, oneLine(reason))
	return 1
}

func defaultKubeAPI() string {
	if h, p := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); h != "" && p != "" {
		return "https://" + net.JoinHostPort(h, p)
	}
	return "https://kubernetes.default.svc"
}

// check validates the flags; for bind it returns the binding's non-secret keys, checked as the
// probe checks a binding.
func (c bindConfig) check() (map[string]string, error) {
	switch {
	case !contextID.MatchString(c.context):
		return nil, fmt.Errorf("--context %q is not a Context name", c.context)
	case !dnsLabel.MatchString(c.namespace):
		return nil, fmt.Errorf("--namespace %q is not a namespace", c.namespace)
	case !dnsLabel.MatchString(c.cluster):
		return nil, fmt.Errorf("--cluster %q is not a cluster name", c.cluster)
	case !regexp.MustCompile(`^mounted/data/` + regexp.QuoteMeta(c.namespace) + `/(shared|sa/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)/binding-[a-z][a-z0-9-]{0,30}/e[1-9][0-9]{0,8}$`).MatchString(c.path):
		return nil, fmt.Errorf("--binding-path %q is not mounted/data/%s/shared/binding-<alias>/e<n> or mounted/data/%s/sa/<service account>/binding-<alias>/e<n>", c.path, c.namespace, c.namespace)
	case !sqlIdent.MatchString(c.role) || strings.HasPrefix(c.role, "pg_") || c.role == "postgres":
		return nil, fmt.Errorf("--role %q is not a role name a Context may own", c.role)
	case !sqlIdent.MatchString(c.owner) || strings.HasPrefix(c.owner, "pg_") || c.owner == "postgres":
		return nil, fmt.Errorf("--owner %q is not a role name a Context may own", c.owner)
	case !sqlIdent.MatchString(c.database) || reservedDBs[c.database]:
		return nil, fmt.Errorf("--database %q is not a database name a Context may own", c.database)
	case !vaultSegs.MatchString(c.baoAuthPath):
		return nil, fmt.Errorf("--openbao-auth-path %q is not a mount path", c.baoAuthPath)
	case !dnsLabel.MatchString(c.baoRole):
		return nil, fmt.Errorf("--openbao-role %q is not a role name", c.baoRole)
	case c.baoJWTFile == "" || c.kubeTokenFile == "" || c.kubeCAFile == "":
		return nil, errors.New("--openbao-jwt-file, --kube-token-file and --kube-ca-file must not be empty")
	case c.wait <= 0:
		return nil, errors.New("--wait must be positive")
	}
	for flagName, raw := range map[string]string{"--openbao-addr": c.baoAddr, "--kube-api": c.kubeAPI} {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil ||
			(u.Scheme != "https" && (u.Scheme != "http" || flagName != "--openbao-addr")) {
			return nil, fmt.Errorf("%s %q is not an address (scheme://host[:port])", flagName, raw)
		}
	}
	if c.verb != "bind" {
		return nil, nil
	}
	if c.provider == "" {
		return nil, errors.New("--provider must not be empty")
	}
	// ca.crt is written empty: the probe chart mounts every key of the contract (one
	// CSI object each, and the OpenBao CSI provider fails the mount on an absent
	// key), and an empty file is a key without a value (readBinding).
	keys := map[string]string{"type": "postgresql", "provider": c.provider, "host": c.host, "port": c.port,
		"database": c.database, "username": c.role, "password": "-", "sslmode": c.sslmode, "ca.crt": ""}
	if _, err := checkPostgres(keys); err != nil {
		return nil, err
	}
	delete(keys, "password")
	return keys, nil
}

// fingerprint names the non-secret keys of a binding, so a change of any of them rewrites it.
func fingerprint(keys map[string]string) string {
	names := make([]string, 0, len(keys))
	for k := range keys {
		if k != "password" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	h := sha256.New()
	for _, k := range names {
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, keys[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// roleState is what the primary says about the Context's role and database.
type roleState struct {
	hasPassword bool
	marker      string
}

func bind(ctx context.Context, c bindConfig, keys map[string]string) (string, error) {
	k, err := newKube(c)
	if err != nil {
		return "", err
	}
	var st roleState
	var pod string
	if err := waitReady(ctx, c, func(wctx context.Context) error {
		var err error
		if pod, err = k.primary(wctx, c.namespace, c.cluster); err != nil {
			return err
		}
		st, err = k.state(wctx, c, pod)
		return err
	}); err != nil {
		return "", err
	}
	bao, err := baoLogin(ctx, c)
	if err != nil {
		return "", err
	}
	defer bao.revoke()
	rel := strings.TrimPrefix(c.path, "mounted/data/")
	meta, err := bao.meta(ctx, rel)
	if err != nil {
		return "", err
	}
	fp := fingerprint(keys)
	if meta.live && st.hasPassword && st.marker == fmt.Sprintf("%d-%s", meta.current, fp) {
		return fmt.Sprintf("kept binding version %d at %s: role %s carries its password and marker", meta.current, c.path, c.role), nil
	}
	secret := make([]byte, 32)
	salt := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	password := base64.RawURLEncoding.EncodeToString(secret)
	verifier, err := scramVerifier(password, salt)
	if err != nil {
		return "", err
	}
	data := map[string]string{"password": password}
	for key, v := range keys {
		data[key] = v
	}
	version, err := bao.write(ctx, rel, meta.current, data)
	if err != nil {
		return "", err
	}
	marker := fmt.Sprintf("%d-%s", version, fp)
	got, err := k.psql(ctx, c.namespace, pod, applySQL(c.role, c.owner, version, marker, verifier))
	if err != nil {
		return "", fmt.Errorf("wrote binding version %d; setting the password of role %s failed (the next run rewrites it): %v", version, c.role, err)
	}
	sum := sha256.Sum256([]byte(verifier))
	if got != hex.EncodeToString(sum[:]) {
		return "", fmt.Errorf("wrote binding version %d; the password of role %s does not read back", version, c.role)
	}
	return fmt.Sprintf("wrote binding version %d at %s and set the password of role %s (marker %s)", version, c.path, c.role, marker), nil
}

func remove(ctx context.Context, c bindConfig) (string, error) {
	k, err := newKube(c)
	if err != nil {
		return "", err
	}
	var pod string
	if err := waitReady(ctx, c, func(wctx context.Context) error {
		var err error
		pod, err = k.primary(wctx, c.namespace, c.cluster)
		return err
	}); err != nil {
		return "", err
	}
	ended, err := k.psql(ctx, c.namespace, pod, removeSQL(c.role))
	if err != nil {
		return "", fmt.Errorf("taking the password off role %s: %v", c.role, err)
	}
	bao, err := baoLogin(ctx, c)
	if err != nil {
		return "", err
	}
	defer bao.revoke()
	if err := bao.remove(ctx, strings.TrimPrefix(c.path, "mounted/data/")); err != nil {
		return "", err
	}
	return fmt.Sprintf("took the password off role %s, ended %s of its sessions and deleted %s; database %s stays", c.role, ended, c.path, c.database), nil
}

// waitReady runs look until it succeeds or fails with an error other than errNotReady, waiting
// bindPoll between two tries for at most c.wait. A look the deadline cuts short after the cluster
// was seen not ready reports that state, not the cut.
func waitReady(ctx context.Context, c bindConfig, look func(context.Context) error) error {
	wctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()
	deadline, _ := wctx.Deadline()
	var last error
	for {
		err := look(wctx)
		if err == nil {
			return nil
		}
		var nr errNotReady
		switch {
		case (wctx.Err() != nil || !time.Now().Before(deadline)) && last != nil:
			// The deadline cut this look short: report what the looks before it saw. A socket
			// deadline can fire a moment before the context's own timer marks it done.
		case errors.As(err, &nr):
			last = err
		default:
			return err
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("not ready after %s: %v", c.wait, last)
		case <-time.After(bindPoll):
		}
	}
}

func markerSelect(role string) string {
	return fmt.Sprintf("SELECT substr(c, %d) FROM pg_catalog.pg_db_role_setting s JOIN pg_catalog.pg_roles o ON o.oid = s.setrole, "+
		"unnest(s.setconfig) AS c WHERE o.rolname = '%s' AND s.setdatabase = 0 AND c LIKE '%s=%%'", len(markerGUC)+2, role, markerGUC)
}

// stateSQL reads five fields: in recovery, the login role is there (as a member of the owner when it
// is not the owner itself), the owner owns the database, the login has a password, its marker.
func stateSQL(role, owner, database string) string {
	exists := fmt.Sprintf("SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = '%s'", role)
	if owner != role {
		exists = fmt.Sprintf("SELECT 1 FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles r ON r.oid = m.member "+
			"JOIN pg_catalog.pg_roles g ON g.oid = m.roleid WHERE r.rolname = '%s' AND g.rolname = '%s'", role, owner)
	}
	return logOff + fmt.Sprintf("SELECT pg_catalog.pg_is_in_recovery(), "+
		"EXISTS (%[4]s), "+
		"EXISTS (SELECT 1 FROM pg_catalog.pg_database d JOIN pg_catalog.pg_roles o ON o.oid = d.datdba WHERE d.datname = '%[2]s' AND o.rolname = '%[5]s'), "+
		"EXISTS (SELECT 1 FROM pg_catalog.pg_authid WHERE rolname = '%[1]s' AND rolpassword IS NOT NULL), "+
		"COALESCE((%[3]s), '');\n\\q\n", role, database, markerSelect(role), exists, owner)
}

// applySQL sets the password and the marker in one transaction, under a lock per role, and refuses
// when the role already carries a newer binding version (a second writer got there first). A login
// that is not the owner starts every session as the owner, so what it creates is the owner's and the
// Context's other login, before and after a move, keeps its access to it.
func applySQL(role, owner string, version int, marker, verifier string) string {
	actAs := ""
	if owner != role {
		actAs = fmt.Sprintf("  ALTER ROLE \"%s\" SET role = '%s';\n", role, owner)
	}
	return logOff + fmt.Sprintf("BEGIN;\nSELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('%[6]s:%[1]s'));\n"+
		"DO $catalyst$\nDECLARE cur text;\nBEGIN\n"+
		"  %[5]s INTO cur;\n"+
		"  IF cur ~ '^[0-9]+-' AND split_part(cur, '-', 1)::numeric > %[2]d THEN\n"+
		"    RAISE EXCEPTION 'role %[1]s carries binding version %%, newer than %[2]d', cur;\n"+
		"  END IF;\n"+
		"  ALTER ROLE \"%[1]s\" WITH LOGIN PASSWORD '%[4]s';\n"+
		"  ALTER ROLE \"%[1]s\" SET %[6]s = '%[3]s';\n"+actAs+
		"END\n$catalyst$;\nCOMMIT;\n"+
		"SELECT encode(sha256(convert_to(rolpassword, 'UTF8')), 'hex') FROM pg_catalog.pg_authid WHERE rolname = '%[1]s';\n\\q\n",
		role, version, marker, verifier, markerSelect(role), markerGUC)
}

func removeSQL(role string) string {
	return logOff + fmt.Sprintf("BEGIN;\nSELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('%[2]s:%[1]s'));\n"+
		"DO $catalyst$\nBEGIN\n"+
		"  IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = '%[1]s') THEN\n"+
		"    ALTER ROLE \"%[1]s\" WITH PASSWORD NULL;\n"+
		"    ALTER ROLE \"%[1]s\" RESET %[2]s;\n"+
		"  END IF;\n"+
		"END\n$catalyst$;\nCOMMIT;\n"+
		"SELECT count(pg_catalog.pg_terminate_backend(pid)) FROM pg_catalog.pg_stat_activity WHERE usename = '%[1]s';\n\\q\n",
		role, markerGUC)
}

// ---- Kubernetes ----

type kube struct {
	api    string
	token  string
	tls    *tls.Config
	client *http.Client
}

// trust verifies a server against the certificates of caFile and no others.
func trust(server, caFile string) (*tls.Config, error) {
	ca, err := os.ReadFile(caFile) // #nosec G304 -- a CA file the Job mounts, named by its own arguments
	if err != nil {
		return nil, fmt.Errorf("reading the %s CA: %v", server, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("the %s CA %s holds no PEM certificate", server, caFile)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

func newKube(c bindConfig) (*kube, error) {
	token, err := os.ReadFile(c.kubeTokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the Kubernetes token: %v", err)
	}
	t, err := trust("Kubernetes", c.kubeCAFile)
	if err != nil {
		return nil, err
	}
	return &kube{api: c.kubeAPI, token: strings.TrimSpace(string(token)), tls: t,
		client: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: t}}}, nil
}

// primary is the one running pod CloudNativePG labels as the cluster's primary.
func (k *kube) primary(ctx context.Context, ns, cluster string) (string, error) {
	q := url.Values{"labelSelector": {"cnpg.io/cluster=" + cluster + ",cnpg.io/instanceRole=primary"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.api+"/api/v1/namespaces/"+ns+"/pods?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	resp, err := k.client.Do(req)
	if err != nil {
		return "", errNotReady{fmt.Sprintf("listing the pods of cluster %s: %v", cluster, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("listing the pods of cluster %s: HTTP %d", cluster, resp.StatusCode)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", fmt.Errorf("listing the pods of cluster %s: %v", cluster, err)
	}
	var running []string
	for _, p := range list.Items {
		if p.Status.Phase == "Running" && p.Metadata.DeletionTimestamp == nil && dnsSubdomain(p.Metadata.Name) {
			running = append(running, p.Metadata.Name)
		}
	}
	if len(running) != 1 {
		return "", errNotReady{fmt.Sprintf("cluster %s has %d running primary pods, want 1", cluster, len(running))}
	}
	return running[0], nil
}

func dnsSubdomain(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !dnsLabel.MatchString(part) {
			return false
		}
	}
	return true
}

// state reads the Context's role and database on the primary.
func (k *kube) state(ctx context.Context, c bindConfig, pod string) (roleState, error) {
	line, err := k.psql(ctx, c.namespace, pod, stateSQL(c.role, c.owner, c.database))
	var ee execError
	if errors.As(err, &ee) && ee.code == 2 {
		return roleState{}, errNotReady{fmt.Sprintf("the server in pod %s does not accept connections yet", pod)}
	}
	if err != nil {
		return roleState{}, err
	}
	f := strings.Split(line, "|")
	if len(f) != 5 {
		return roleState{}, fmt.Errorf("the state of role %s reads %d fields, want 5", c.role, len(f))
	}
	switch {
	case f[0] != "f":
		return roleState{}, errNotReady{fmt.Sprintf("pod %s is in recovery, not a primary", pod)}
	case f[1] != "t" && c.owner != c.role:
		return roleState{}, errNotReady{fmt.Sprintf("role %s, a member of role %s, does not exist yet", c.role, c.owner)}
	case f[1] != "t":
		return roleState{}, errNotReady{fmt.Sprintf("role %s does not exist yet", c.role)}
	case f[2] != "t":
		return roleState{}, errNotReady{fmt.Sprintf("database %s owned by role %s does not exist yet", c.database, c.owner)}
	}
	return roleState{hasPassword: f[3] == "t", marker: f[4]}, nil
}

// psql runs a script on the pod through the exec API (WebSocket, channel protocol v5 or v4) and
// returns the last line of its output.
func (k *kube) psql(ctx context.Context, ns, pod, script string) (string, error) {
	q := url.Values{"container": {"postgres"}, "stdin": {"true"}, "stdout": {"true"}, "stderr": {"true"},
		"command": {"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres", "-t", "-A"}}
	loc, err := url.Parse(k.api + "/api/v1/namespaces/" + ns + "/pods/" + url.PathEscape(pod) + "/exec?" + q.Encode())
	if err != nil {
		return "", err
	}
	loc.Scheme = "wss"
	cfg, err := websocket.NewConfig(loc.String(), k.api)
	if err != nil {
		return "", err
	}
	cfg.Protocol = []string{"v5.channel.k8s.io", "v4.channel.k8s.io"}
	cfg.Header = http.Header{"Authorization": {"Bearer " + k.token}}
	cfg.TlsConfig = k.tls
	ws, err := cfg.DialContext(ctx)
	if err != nil {
		return "", fmt.Errorf("exec in pod %s: %v", pod, err)
	}
	defer func() { _ = ws.Close() }()
	if d, ok := ctx.Deadline(); ok {
		_ = ws.SetDeadline(d)
	} else {
		_ = ws.SetDeadline(time.Now().Add(2 * time.Minute))
	}
	if err := websocket.Message.Send(ws, append([]byte{0}, script...)); err != nil {
		return "", fmt.Errorf("exec in pod %s: %v", pod, err)
	}
	if len(ws.Config().Protocol) == 1 && ws.Config().Protocol[0] == "v5.channel.k8s.io" {
		if err := websocket.Message.Send(ws, []byte{255, 0}); err != nil {
			return "", fmt.Errorf("exec in pod %s: %v", pod, err)
		}
	}
	var stdout, stderr bytes.Buffer
	var status *execStatus
	for {
		var frame []byte
		if err := websocket.Message.Receive(ws, &frame); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", fmt.Errorf("exec in pod %s: %v", pod, err)
		}
		if len(frame) == 0 {
			continue
		}
		switch frame[0] {
		case 1:
			stdout.Write(frame[1:])
		case 2:
			stderr.Write(frame[1:])
		case 3:
			status = &execStatus{}
			if err := json.Unmarshal(frame[1:], status); err != nil {
				return "", fmt.Errorf("exec in pod %s: exit status: %v", pod, err)
			}
		}
		if stdout.Len()+stderr.Len() > 1<<20 {
			return "", fmt.Errorf("exec in pod %s: more than 1 MiB of output", pod)
		}
	}
	switch {
	case status == nil:
		return "", fmt.Errorf("exec in pod %s ended without an exit status", pod)
	case status.Status != "Success":
		code := -1
		for _, cause := range status.Details.Causes {
			if cause.Reason == "ExitCode" {
				if n, err := strconv.Atoi(cause.Message); err == nil {
					code = n
				}
			}
		}
		return "", execError{code: code, msg: fmt.Sprintf("psql in pod %s failed (exit code %d)%s", pod, code, psqlErrors(stderr.String()))}
	}
	return lastLine(stdout.String()), nil
}

type execStatus struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Details struct {
		Causes []struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"causes"`
	} `json:"details"`
}

// execError is a command that ran and ended with a non-zero exit code (psql: 1 an error of its
// own, 2 no connection to the server, 3 an error in the script).
type execError struct {
	code int
	msg  string
}

func (e execError) Error() string { return e.msg }

var verifierText = regexp.MustCompile(`SCRAM-SHA-256\$[A-Za-z0-9+/=:$]*`)

// psqlErrors keeps the ERROR and FATAL lines of psql's output, never the lines that quote a
// statement, and blanks any verifier.
func psqlErrors(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "ERROR:") || strings.Contains(l, "FATAL:") {
			keep = append(keep, verifierText.ReplaceAllString(strings.TrimSpace(l), "<verifier>"))
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return ": " + strings.Join(keep, "; ")
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// ---- OpenBao ----

type openBao struct {
	addr   string
	token  string
	client *http.Client
}

type kvMeta struct {
	current int
	live    bool
}

var errCAS = errors.New("check-and-set")

func baoLogin(ctx context.Context, c bindConfig) (*openBao, error) {
	jwt, err := os.ReadFile(c.baoJWTFile)
	if err != nil {
		return nil, fmt.Errorf("OpenBao token: %v", err)
	}
	b := &openBao{addr: c.baoAddr, client: &http.Client{Timeout: 30 * time.Second}}
	if c.baoCAFile != "" {
		t, err := trust("OpenBao", c.baoCAFile)
		if err != nil {
			return nil, err
		}
		b.client.Transport = &http.Transport{TLSClientConfig: t}
	}
	var resp struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	body := map[string]any{"role": c.baoRole, "jwt": strings.TrimSpace(string(jwt))}
	if _, err := b.do(ctx, http.MethodPost, "auth/"+c.baoAuthPath+"/login", body, &resp, http.StatusOK); err != nil {
		return nil, fmt.Errorf("OpenBao login as role %s: %v", c.baoRole, err)
	}
	if resp.Auth.ClientToken == "" {
		return nil, fmt.Errorf("OpenBao login as role %s returned no token", c.baoRole)
	}
	b.token = resp.Auth.ClientToken
	return b, nil
}

func (b *openBao) do(ctx context.Context, method, path string, body, into any, ok ...int) (int, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, rd)
	if err != nil {
		return 0, err
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	for _, code := range ok {
		if resp.StatusCode == code {
			if into != nil && len(raw) > 0 {
				if err := json.Unmarshal(raw, into); err != nil {
					return resp.StatusCode, fmt.Errorf("%s %s: %v", method, path, err)
				}
			}
			return resp.StatusCode, nil
		}
	}
	var e struct {
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(raw, &e)
	msg := strings.Join(e.Errors, "; ")
	if strings.Contains(msg, "check-and-set") {
		return resp.StatusCode, fmt.Errorf("%w: %s", errCAS, msg)
	}
	return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, msg)
}

func (b *openBao) meta(ctx context.Context, rel string) (kvMeta, error) {
	var resp struct {
		Data struct {
			CurrentVersion int `json:"current_version"`
			Versions       map[string]struct {
				DeletionTime string `json:"deletion_time"`
				Destroyed    bool   `json:"destroyed"`
			} `json:"versions"`
		} `json:"data"`
	}
	code, err := b.do(ctx, http.MethodGet, "mounted/metadata/"+rel, nil, &resp, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return kvMeta{}, fmt.Errorf("reading the metadata of the binding: %v", err)
	}
	if code == http.StatusNotFound {
		return kvMeta{}, nil
	}
	m := kvMeta{current: resp.Data.CurrentVersion}
	if v, ok := resp.Data.Versions[strconv.Itoa(m.current)]; ok && m.current > 0 && v.DeletionTime == "" && !v.Destroyed {
		m.live = true
	}
	return m, nil
}

func (b *openBao) write(ctx context.Context, rel string, cas int, data map[string]string) (int, error) {
	var resp struct {
		Data struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	body := map[string]any{"options": map[string]int{"cas": cas}, "data": data}
	if _, err := b.do(ctx, http.MethodPost, "mounted/data/"+rel, body, &resp, http.StatusOK); err != nil {
		if errors.Is(err, errCAS) {
			return 0, fmt.Errorf("another writer changed the binding since version %d was read (check-and-set); the role is left as it was", cas)
		}
		return 0, fmt.Errorf("writing the binding: %v", err)
	}
	if resp.Data.Version <= cas {
		return 0, fmt.Errorf("writing the binding returned version %d, want more than %d", resp.Data.Version, cas)
	}
	return resp.Data.Version, nil
}

func (b *openBao) remove(ctx context.Context, rel string) error {
	if _, err := b.do(ctx, http.MethodDelete, "mounted/metadata/"+rel, nil, nil, http.StatusNoContent, http.StatusOK, http.StatusNotFound); err != nil {
		return fmt.Errorf("deleting the binding: %v", err)
	}
	return nil
}

// revoke ends the Job's OpenBao token; a failure leaves it to expire (15 minutes).
func (b *openBao) revoke() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = b.do(ctx, http.MethodPost, "auth/token/revoke-self", nil, nil, http.StatusNoContent, http.StatusOK)
}
