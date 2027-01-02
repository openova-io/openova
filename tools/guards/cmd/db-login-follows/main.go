// Command db-login-follows holds that every workload with a login of a static
// database role follows a change of that role's password without a hand.
//
// OpenBao's database engine rotates a static role's password; the copy a
// consumer mounts shows the new one after at most 3660 s
// (platform/secrets-lib, README). A process that read the password once, at
// its start, keeps the old one: the database refuses each new connection while
// the Pod and its release still read Ready. So a consumer does one of two
// things:
//
//	rolls           Reloader replaces its Pods when the Secrets Store CSI driver
//	                mounts a new version: the workload names the
//	                SecretProviderClass in the annotation
//	                secretproviderclass.reloader.stakater.com/reload;
//	per connection  it reads the mounted file each time it opens a connection.
//
// The table `consumers` below says which, and where the source shows it. The
// guard finds the logins itself, in the source tree:
//
//	S1  each entry of a `static:` list of a kit slot
//	    (clusters/_template/bootstrap-kit), named slot:<namespace>/<service
//	    account>/<database>;
//	S2  each chart of platform/ and products/ whose templates mount or bind a
//	    static role (openova.dbCopyPath, openova.dbCredentials or
//	    openova.dbBinder with a static role), named chart:<folder>.
//
// A finding (exit 1) is: a login no row of the table answers for; a row whose
// login is gone; a row whose evidence is not in the source. A line that is a
// comment is no evidence. A workload that gets the password from another one
// and not from the file (the job service of Harbor asks the core once) is not
// found by S1 or S2: its row stands beside the row of the workload it asks.
//
// It reads the source and not the render of the kit, because that render does
// not apply a release's postRenderers, where two of the annotations are.
//
// It stops (exit 2) when the tree cannot be read or holds no login at all: a
// tree that judged nothing is not a pass.
//
// Not covered, by design: whether the evidence of `per connection` is true at
// run time (the test of that component holds it) and a dynamic database user
// (a new user a lease, never a new password).
//
// Usage, from tools/guards:
//
//	go run ./cmd/db-login-follows [-root <repository>]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const (
	kitDir     = "clusters/_template/bootstrap-kit"
	annotation = "secretproviderclass.reloader.stakater.com/reload: "
)

// consumer is one workload that logs in as a static role.
type consumer struct {
	workload string
	logins   []string // the logins found by S1 and S2 it answers for
	file     string   // where the source shows how it follows
	class    string   // rolls: the SecretProviderClass its annotation names
	patched  string   // rolls by a post-render patch of a slot: the name the patch targets
	reads    string   // per connection: the code that reads the file or names it
}

func (c consumer) how() string {
	if c.class != "" {
		return "rolls"
	}
	return "per connection"
}

var consumers = []consumer{
	{workload: "Keycloak", logins: []string{"slot:keycloak/keycloak/keycloak", "chart:platform/keycloak"},
		file: kitDir + "/09-keycloak.yaml", class: "keycloak-admin"},
	{workload: "Harbor core", logins: []string{"slot:harbor/harbor-core/registry", "chart:platform/harbor"},
		file: kitDir + "/19-harbor.yaml", class: "harbor-core-db", patched: "harbor-core"},
	// Reads the core's configuration, password included, once at its start.
	{workload: "Harbor job service", logins: []string{"slot:harbor/harbor-core/registry"},
		file: kitDir + "/19-harbor.yaml", class: "harbor-core-db", patched: "harbor-jobservice"},
	{workload: "Grafana", logins: []string{"slot:grafana/grafana/grafana", "chart:platform/grafana"},
		file: "platform/grafana/chart/values.yaml", class: "grafana-sso"},
	{workload: "PowerDNS-Admin", logins: []string{"slot:powerdns-admin/powerdns-admin/pda", "chart:platform/powerdns-admin"},
		file: "platform/powerdns-admin/chart/templates/deployment.yaml", class: "powerdns-admin"},
	{workload: "Organization service", logins: []string{"slot:org-services/organizations/org_organizations", "chart:products/catalyst"},
		file: "products/catalyst/chart/templates/org-services/organization.yaml", class: "organizations-db"},
	// wp-config.php of the image reads the file at each request.
	{workload: "WordPress", logins: []string{"chart:platform/wordpress-tenant"},
		file: "platform/wordpress-tenant/chart/templates/generated-secrets.yaml", reads: "WORDPRESS_DB_PASSWORD_FILE:"},
	{workload: "operations records", logins: []string{"chart:products/ops-records"},
		file: "products/ops-records/internal/store/postgres.go", reads: "pc.BeforeConnect = func("},
	{workload: "notification", logins: []string{"chart:platform/notification"},
		file: "core/services/notification/cmd/notices/database.go", reads: "os.ReadFile(filepath.Clean(filepath.Join(d.CredentialsDir, name)))"},
}

// carriers hold the mechanism itself and log in to nothing: the library, and
// the chart that binds what a slot lists (S1 finds each of those).
var carriers = map[string]bool{"platform/secrets-lib": true, "platform/postgres": true}

var (
	staticList  = regexp.MustCompile(`^( *)static:\s*(.*)$`)
	staticEntry = regexp.MustCompile(`^- *\{(.*)\}$`)
	helmComment = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	staticRole  = regexp.MustCompile(`openova\.dbCopyPath|"mode"\s+"static"|"static"\s+\(list`)
)

// code returns the lines of a file that are no comment, untrimmed.
func code(raw []byte) []string {
	var out []string
	for _, l := range strings.Split(helmComment.ReplaceAllString(string(raw), ""), "\n") {
		if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			continue
		}
		out = append(out, l)
	}
	return out
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// slotLogins reads the static lists of one slot. An entry it cannot read is an
// error: an unread login is one nobody judges.
func slotLogins(name string, lines []string) ([]string, error) {
	var out []string
	for i := 0; i < len(lines); i++ {
		m := staticList.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		if m[2] != "" {
			if strings.HasPrefix(m[2], "[") && strings.ReplaceAll(m[2], " ", "") != "[]" {
				return nil, fmt.Errorf("%s: write a static list one entry a line, not %q", name, m[2])
			}
			continue // empty, or a value of another meaning (a role's name)
		}
		for i+1 < len(lines) {
			next := strings.TrimSpace(lines[i+1])
			if d := indent(lines[i+1]); d < len(m[1]) || d == len(m[1]) && !strings.HasPrefix(next, "- ") {
				break
			}
			i++
			e := staticEntry.FindStringSubmatch(next)
			if e == nil {
				return nil, fmt.Errorf("%s: the static entry %q is not of the form - {serviceAccount: ..., namespace: ..., database: ...}", name, next)
			}
			f := map[string]string{}
			for _, kv := range strings.Split(e[1], ",") {
				k, v, _ := strings.Cut(kv, ":")
				f[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
			if f["namespace"] == "" || f["serviceAccount"] == "" || f["database"] == "" {
				return nil, fmt.Errorf("%s: the static entry %q names no namespace, serviceAccount or database", name, next)
			}
			out = append(out, "slot:"+f["namespace"]+"/"+f["serviceAccount"]+"/"+f["database"])
		}
	}
	return out, nil
}

// logins finds S1 and S2: login -> the file that shows it.
func logins(root string) (map[string]string, error) {
	found := map[string]string{}
	slots, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(kitDir), "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(slots) == 0 {
		return nil, fmt.Errorf("no slot under %s", kitDir)
	}
	for _, s := range slots {
		raw, err := os.ReadFile(s) // #nosec G304 -- the tree is the guard's own input
		if err != nil {
			return nil, err
		}
		rel := kitDir + "/" + filepath.Base(s)
		ls, err := slotLogins(rel, code(raw))
		if err != nil {
			return nil, err
		}
		for _, l := range ls {
			found[l] = rel
		}
	}
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "tests") {
				return filepath.SkipDir
			}
			ext := filepath.Ext(p)
			if d.IsDir() || ext != ".yaml" && ext != ".yml" && ext != ".tpl" {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			chart, _, ok := strings.Cut(rel, "/chart/templates/")
			if !ok {
				// A chart in another folder, for example products/<x>/charts/<y>.
				if chart, _, ok = strings.Cut(rel, "/templates/"); !ok {
					return nil
				}
			}
			if carriers[chart] {
				return nil
			}
			raw, err := os.ReadFile(p) // #nosec G304 G122 -- the tree is the guard's own input
			if err != nil {
				return err
			}
			if staticRole.MatchString(strings.Join(code(raw), "\n")) {
				found["chart:"+chart] = rel
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// patchCarries says whether a post-render patch that targets the workload sets
// the line. A patch runs from its `- target:` to the next line that is not
// indented deeper.
func patchCarries(lines []string, workload, want string) bool {
	for i, l := range lines {
		if strings.TrimSpace(l) != "- target:" {
			continue
		}
		named, set := false, false
		for _, p := range lines[i+1:] {
			if indent(p) <= indent(l) {
				break
			}
			switch strings.TrimSpace(p) {
			case "name: " + workload:
				named = true
			case want:
				set = true
			}
		}
		if named && set {
			return true
		}
	}
	return false
}

// shown says whether the source shows that the consumer follows; the text is
// what is missing otherwise.
func (c consumer) shown(root string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(c.file))) // #nosec G304 -- a path of the table
	if errors.Is(err, fs.ErrNotExist) {
		return c.file + " does not exist", nil
	}
	if err != nil {
		return "", err
	}
	lines := code(raw)
	if c.patched != "" {
		if !patchCarries(lines, c.patched, annotation+c.class) {
			return fmt.Sprintf("no patch of %s in %s sets %q, so nothing replaces its Pods", c.patched, c.file, annotation+c.class), nil
		}
		return "", nil
	}
	for _, l := range lines {
		if c.class != "" && strings.TrimSpace(l) == annotation+c.class || c.reads != "" && strings.Contains(l, c.reads) {
			return "", nil
		}
	}
	if c.class != "" {
		return fmt.Sprintf("%s does not set %q, so nothing replaces its Pods", c.file, annotation+c.class), nil
	}
	return fmt.Sprintf("%s does not hold %q, so nothing shows that a new connection reads the file", c.file, c.reads), nil
}

func judge(root string, table []consumer) (found map[string]string, findings []string, err error) {
	if found, err = logins(root); err != nil {
		return nil, nil, err
	}
	if len(found) == 0 {
		return nil, nil, errors.New("the tree holds no login of a static database role: nothing was judged")
	}
	answered := map[string]bool{}
	for _, c := range table {
		for _, l := range c.logins {
			answered[l] = true
			if found[l] == "" {
				findings = append(findings, fmt.Sprintf("%s: its login %s is not in the tree any more; take it out of the table", c.workload, l))
			}
		}
		missing, err := c.shown(root)
		if err != nil {
			return nil, nil, err
		}
		if missing != "" {
			findings = append(findings, fmt.Sprintf("%s (%s) keeps the old password after a change: %s", c.workload, c.how(), missing))
		}
	}
	for l, f := range found {
		if !answered[l] {
			findings = append(findings, fmt.Sprintf("%s (%s): no row says how this login follows a change of its password", l, f))
		}
	}
	sort.Strings(findings)
	return found, findings, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	return runTable(args, consumers, stdout, stderr)
}

func runTable(args []string, table []consumer, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("db-login-follows", flag.ContinueOnError)
	fl.SetOutput(stderr)
	root := fl.String("root", "../..", "the repository")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "db-login-follows: unexpected arguments")
		return 2
	}
	found, findings, err := judge(*root, table)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "db-login-follows:", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stdout, "FAIL:", f)
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(stdout, "db-login-follows: %d finding(s). A workload with a login of a static database role either reads the mounted file for each new connection or names its SecretProviderClass in the annotation %s; its row stands in tools/guards/cmd/db-login-follows/main.go.\n", len(findings), strings.TrimSuffix(annotation, ": "))
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "PASS: %d logins of static database roles, %d workloads, each follows a new password by itself\n", len(found), len(table))
	return 0
}
