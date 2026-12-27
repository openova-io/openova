package bootstrapkit

// SOV-311: no object of the kit names an issuer that nothing provides. The
// parent's two central issuers left every Sovereign with this story; a
// Certificate or an ingress that still names one waits for a certificate that
// never comes, and no render of one chart sees it, because the issuer and the
// object that names it live in different charts.
//
// Rendering every chart of the kit inside one test does not finish in the
// package's time limit (the dependency builds fetch from the network), so this
// test reads less, and says exactly what.
//
// What it reads, for each pass of kiPasses (the fixture today.env with
// kiOverrides and the pass's keys, applied as Flux's post-build substitution):
//
//   - Named: every Certificate's spec.issuerRef and every
//     cert-manager.io/cluster-issuer or cert-manager.io/issuer annotation of
//     the raw objects of clusters/_template/bootstrap-kit and
//     clusters/_template/sovereign-tls.
//   - Named: for each HelmRelease of the kit, every key of kiReaders: a chart
//     key that holds an issuer name. Its value is the release's: the chart's
//     values.yaml, then each valuesFrom ConfigMap the kit itself holds, then
//     spec.values. An empty value falls back to the chart template's own
//     `.Values.<key> | default "<name>"`. The key counts only when its
//     declared gates hold.
//   - Provided: every ClusterIssuer and Issuer of those raw objects, and of
//     `helm template` of the two charts of kiRendered (the DNS webhook chart's
//     issuers and bp-cert-manager-issuers) with their kit values.
//   - Kept honest: every key of an installed chart that names an issuer (its
//     values.yaml, the release's values, a `.Values.<path>` of its templates)
//     must be on kiReaders or on kiOthers, so a new reader cannot hide; and
//     every entry of both lists must still be found, so the lists cannot rot.
//
// What it cannot see:
//
//   - a template that writes an issuer name as a literal, or as a default in a
//     form other than `| default "<name>"`, or reaches its key through a
//     variable or `index` (only a rendered chart shows those);
//   - the defaults inside a vendored subchart archive;
//   - a condition of a template beyond the declared gates: bp-catalyst-platform
//     writes its wildcard Certificates only for org-pool zones, and the test
//     needs the issuer whenever wildcardCert.enabled (it errs towards failing);
//   - a valuesFrom Secret, or a ConfigMap the kit does not hold;
//   - per-Organization charts (bp-stalwart-tenant and the like) and the
//     Organization controller's own default, which their own tests pin
//     (platform/stalwart-tenant/chart/tests/tls-render.sh,
//     TestConsoleTLSDefaultIssuerIsTheOwnZonePair);
//   - whether a provided issuer can issue (its zone, solver and account).

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"
)

// kiOverrides are the kit keys a Sovereign of the reference cloud holds where
// the fixture today.env holds another or none: the wildcard issuer as the
// provider packs write it (letsencrypt-dns01-<prod|staging>-own-zone), the
// Organization DNS the Sovereign serves itself, and one Organization pool
// beside the primary zone.
var kiOverrides = map[string]string{
	"WILDCARD_CERT_ISSUER": "letsencrypt-dns01-prod-own-zone",
	"ORG_DNS":              "local",
	"PARENT_DOMAINS_YAML":  `[{name: "example.test", role: "primary"}, {name: "example.homes", role: "org-pool"}]`,
}

// kiPasses are the two shapes of a Sovereign: the production issuers, and the
// staging issuers with the cluster mesh on (its API server certificate comes
// from sovereign-mesh-ca).
var kiPasses = []struct {
	name string
	vars map[string]string
}{
	{"prod", map[string]string{}},
	{"staging-and-mesh", map[string]string{
		"WILDCARD_CERT_USE_STAGING": "true",
		"WILDCARD_CERT_ISSUER":      "letsencrypt-dns01-staging-own-zone",
		"CILIUM_MESH_ENABLED":       "true",
	}},
}

// kiGate is a condition on a release value: want "true" holds for a value Go
// templates treat as true, "false" for one they treat as false, any other
// want for a value that prints as want.
type kiGate struct{ path, want string }

// kiKey is a chart key that holds an issuer name. kindPath, when set, is the
// key that says ClusterIssuer or Issuer; without it the name is a
// ClusterIssuer's.
type kiKey struct {
	chart, path, kindPath string
	gates                 []kiGate
}

var kiReaders = []kiKey{
	{"bp-catalyst-platform", "wildcardCert.issuerName", "", []kiGate{{"wildcardCert.enabled", "true"}, {"wildcardCert.useStaging", "false"}}},
	{"bp-catalyst-platform", "wildcardCert.issuerNameStaging", "", []kiGate{{"wildcardCert.enabled", "true"}, {"wildcardCert.useStaging", "true"}}},
	// The Organization controller's console certificate issuer (env
	// CATALYST_CONSOLE_TLS_CLUSTER_ISSUER), set when the Sovereign serves the
	// Organizations' DNS itself.
	{"bp-catalyst-platform", "global.wildcardCertIssuer", "", []kiGate{{"global.orgDNS", "local"}}},
	{"bp-powerdns", "api.tls.issuer", "", []kiGate{{"api.enabled", "true"}, {"api.gateway.enabled", "false"}}},
	// No template of bp-harbor reads it yet; it counts when it is switched on.
	{"bp-harbor", "harborOverlay.certificate.issuerRef.name", "harborOverlay.certificate.issuerRef.kind", []kiGate{{"harborOverlay.certificate.enabled", "true"}}},
	{"bp-seaweedfs", "seaweedfs.certificates.issuer.name", "seaweedfs.certificates.issuer.kind", []kiGate{{"seaweedfs.global.enableSecurity", "true"}}},
	{"bp-stalwart-sovereign", "certificate.issuerName", "certificate.issuerKind", nil},
	{"bp-cilium", "cilium.clustermesh.apiserver.tls.auto.certManagerIssuerRef.name", "cilium.clustermesh.apiserver.tls.auto.certManagerIssuerRef.kind", []kiGate{
		{"cilium.clustermesh.useAPIServer", "true"},
		{"cilium.clustermesh.apiserver.tls.auto.enabled", "true"},
		{"cilium.clustermesh.apiserver.tls.auto.method", "certmanager"},
	}},
}

// kiOther is a key that says issuer and holds no issuer name; it covers the
// keys below it.
type kiOther struct{ chart, path, why string }

var kiOthers = []kiOther{
	{"bp-powerdns", "delegatedZone.issuer", "a switch of the delegated zone's issuer pair, not a name: the webhook chart's ownZone renders the pair"},
	{"bp-stalwart-sovereign", "certificate.issuerKind", "the kind of certificate.issuerName"},
	{"bp-kyverno", "kyverno.admissionController.certManager.createSelfSignedIssuer", "a switch: the chart writes its own self-signed Issuer for its webhook"},
	{"bp-kagent", "apiAuthentication.issuer", "the iss claim of the tokens the API server accepts, not a certificate issuer"},
	{"bp-model-gateway", "auth.issuer", "the iss claim of agent tokens, not a certificate issuer"},
	{"bp-openova-mcp", "auth.expectedIssuer", "the iss claim of the sessions it accepts, not a certificate issuer"},
	{"bp-ops-records", "tokenIssuer", "the iss claim of agent tokens, not a certificate issuer"},
}

// kiRendered are the charts whose issuers the test renders whole; their own
// issuer keys are what the render reads.
var kiRendered = map[string]bool{
	"bp-cert-manager-powerdns-webhook": true,
	"bp-cert-manager-issuers":          true,
}

var kiName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// kiSubstitute applies Flux's post-build substitution to raw text with the
// given keys: ${NAME:=default} and ${NAME:-default} give the default when the
// key is unset or empty, ${NAME=default} and ${NAME-default} only when it is
// unset, and a default may itself hold ${...} (slot 04b's KURED_TIME_ZONE).
// $${ is a literal ${. An unset key without a default stays as written, so
// ftbWithoutBareVariables can drop a value that is nothing else.
func kiSubstitute(s string, vars map[string]string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		if i > 0 && s[i-1] == '$' {
			b.WriteString(s[:i-1])
			b.WriteString("${")
			s = s[i+2:]
			continue
		}
		b.WriteString(s[:i])
		depth, j := 1, i+2
		for j < len(s) && depth > 0 {
			if strings.HasPrefix(s[j:], "${") {
				depth++
				j += 2
				continue
			}
			if s[j] == '}' {
				depth--
			}
			j++
		}
		if depth > 0 {
			b.WriteString(s[i:])
			return b.String()
		}
		b.WriteString(kiExpand(s[i+2:j-1], s[i:j], vars))
		s = s[j:]
	}
}

func kiExpand(body, whole string, vars map[string]string) string {
	name := kiName.FindString(body)
	if name == "" {
		return whole
	}
	rest := body[len(name):]
	op, def := "", ""
	for _, o := range []string{":=", ":-", "=", "-"} {
		if strings.HasPrefix(rest, o) {
			op, def = o, rest[len(o):]
			break
		}
	}
	if op == "" && rest != "" {
		return whole
	}
	v, set := vars[name]
	switch {
	case set && v != "":
		return v
	case op == ":=" || op == ":-":
		return kiSubstitute(def, vars)
	case set:
		return ""
	case op != "":
		return kiSubstitute(def, vars)
	}
	return whole
}

// kiDocs decodes a YAML stream; a part that is not a mapping is skipped.
func kiDocs(text string) []map[string]any {
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(text))
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			return docs
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

func kiString(v any, path ...string) string {
	s, _ := ftbDig(v, path...).(string)
	return s
}

func kiAt(v any, dotted string) any { return ftbDig(v, strings.Split(dotted, ".")...) }

// kiCollect records what one object provides and names. A Certificate's
// issuerRef.kind defaults to Issuer in its own namespace; an issuerRef or an
// annotation whose group is not cert-manager.io names an external issuer this
// test cannot see and is left out. ingress-shim reads the annotations
// cert-manager.io/cluster-issuer and cert-manager.io/issuer (with
// cert-manager.io/issuer-kind and cert-manager.io/issuer-group) on Ingresses
// and Gateways.
func kiCollect(d map[string]any, defNS, from string, need map[string][]string, provide map[string]bool) {
	kind, api := kiString(d, "kind"), kiString(d, "apiVersion")
	name, ns := kiString(d, "metadata", "name"), kiString(d, "metadata", "namespace")
	if ns == "" {
		ns = defNS
	}
	where := fmt.Sprintf("%s: %s %s/%s", from, kind, ns, name)
	ref := func(rk, rn string) string {
		if rk == "ClusterIssuer" {
			return "ClusterIssuer/" + rn
		}
		return "Issuer/" + ns + "/" + rn
	}
	if strings.HasPrefix(api, "cert-manager.io/") {
		switch kind {
		case "ClusterIssuer":
			provide["ClusterIssuer/"+name] = true
		case "Issuer":
			provide["Issuer/"+ns+"/"+name] = true
		case "Certificate":
			if g := kiString(d, "spec", "issuerRef", "group"); g == "" || g == "cert-manager.io" {
				rk := kiString(d, "spec", "issuerRef", "kind")
				key := ref(rk, kiString(d, "spec", "issuerRef", "name"))
				need[key] = append(need[key], where+" (spec.issuerRef)")
			}
		}
	}
	ann, _ := ftbDig(d, "metadata", "annotations").(map[string]any)
	if v, ok := ann["cert-manager.io/cluster-issuer"]; ok {
		s, _ := v.(string)
		need["ClusterIssuer/"+s] = append(need["ClusterIssuer/"+s], where+" (annotation cert-manager.io/cluster-issuer)")
	}
	if v, ok := ann["cert-manager.io/issuer"]; ok {
		if g, _ := ann["cert-manager.io/issuer-group"].(string); g == "" || g == "cert-manager.io" {
			s, _ := v.(string)
			rk, _ := ann["cert-manager.io/issuer-kind"].(string)
			key := ref(rk, s)
			need[key] = append(need[key], where+" (annotation cert-manager.io/issuer)")
		}
	}
}

// kiMerge returns src merged over dst as Helm and Flux merge values: maps
// key by key, anything else replaced.
func kiMerge(dst, src map[string]any) map[string]any {
	out := ftbCopy(dst)
	for k, x := range src {
		if sm, ok := x.(map[string]any); ok {
			if dm, ok := out[k].(map[string]any); ok {
				out[k] = kiMerge(dm, sm)
				continue
			}
			x = ftbCopy(sm)
		}
		out[k] = x
	}
	return out
}

// kiSet sets a dotted path in values, making the maps on the way.
func kiSet(values map[string]any, dotted string, v any) {
	keys := strings.Split(dotted, ".")
	m := values
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

// kiTruthy is Go template truth.
func kiTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case float64:
		return x != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return true
}

func kiHolds(v any, want string) bool {
	switch want {
	case "true":
		return kiTruthy(v)
	case "false":
		return !kiTruthy(v)
	}
	return v != nil && fmt.Sprint(v) == want
}

var kiIssuerWord = regexp.MustCompile(`(?i)issuer`)

// kiIssuerKeys adds every dotted path below prefix whose last segment says
// issuer; a list's items are walked as the segment [].
func kiIssuerKeys(v any, prefix string, out map[string]bool) {
	walk := func(seg string, x any) {
		p := seg
		if prefix != "" {
			p = prefix + "." + seg
		}
		if kiIssuerWord.MatchString(seg) {
			out[p] = true
		}
		kiIssuerKeys(x, p, out)
	}
	switch x := v.(type) {
	case map[string]any:
		for k, y := range x {
			walk(k, y)
		}
	case []any:
		for _, y := range x {
			walk("[]", y)
		}
	}
}

var kiValuesRef = regexp.MustCompile(`\.Values((?:\.[A-Za-z0-9_]+)+)`)

// kiTemplates returns the text of every file of a chart's templates folder.
func kiTemplates(t *testing.T, repo fs.FS, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	sub := path.Join(dir, "templates")
	if _, err := fs.Stat(repo, sub); err != nil {
		return out
	}
	err := fs.WalkDir(repo, sub, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(repo, p)
		if err != nil {
			return err
		}
		out[p] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v", sub, err)
	}
	return out
}

// kiTemplateKeys adds every .Values path of the templates that passes a
// segment saying issuer, cut after the deepest such segment.
func kiTemplateKeys(templates map[string]string, out map[string]bool) {
	for _, text := range templates {
		for _, m := range kiValuesRef.FindAllStringSubmatch(text, -1) {
			segs := strings.Split(strings.TrimPrefix(m[1], "."), ".")
			deepest := -1
			for i, s := range segs {
				if kiIssuerWord.MatchString(s) {
					deepest = i
				}
			}
			if deepest >= 0 {
				out[strings.Join(segs[:deepest+1], ".")] = true
			}
		}
	}
}

// kiTemplateDefaults returns the names the templates give a key with
// `.Values.<key> | default "<name>"`.
func kiTemplateDefaults(templates map[string]string, key string) []string {
	re := regexp.MustCompile(`\.Values\.` + regexp.QuoteMeta(key) + `\s*\|\s*default\s+"([^"]+)"`)
	seen := map[string]bool{}
	var out []string
	for _, text := range templates {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	sort.Strings(out)
	return out
}

// kiUnder reports whether p is q or a path below q.
func kiUnder(p, q string) bool { return p == q || strings.HasPrefix(p, q+".") }

// kiCovered reports whether a key that says issuer is on one of the lists: a
// reader's key or kind key at or below it, or a not-reader at, above or below
// it. It marks the entries it finds.
func kiCovered(chart, key string, readers, others map[int]bool) bool {
	hit := false
	for i, r := range kiReaders {
		if r.chart == chart && (kiUnder(r.path, key) || (r.kindPath != "" && kiUnder(r.kindPath, key))) {
			readers[i], hit = true, true
		}
	}
	for i, o := range kiOthers {
		if o.chart == chart && (kiUnder(key, o.path) || kiUnder(o.path, key)) {
			others[i], hit = true, true
		}
	}
	return hit
}

type kiRelease struct {
	from, name, chart, ns, dir string
	doc                        map[string]any
}

// kiRun is one pass with the given kit keys.
func kiRun(t *testing.T, bin, root string, repo fs.FS, dirs map[string]string, vars map[string]string) {
	t.Helper()
	files, _ := fs.Glob(repo, "clusters/_template/bootstrap-kit/*.yaml")
	tls, _ := fs.Glob(repo, "clusters/_template/sovereign-tls/*.yaml")
	if len(files) == 0 || len(tls) == 0 {
		t.Fatalf("the kit (%d files) or sovereign-tls (%d files) is not where the test reads it", len(files), len(tls))
	}
	need := map[string][]string{}
	provide := map[string]bool{}
	configMaps := map[string]map[string]any{}
	var releases []kiRelease
	for _, f := range append(files, tls...) {
		text, err := fs.ReadFile(repo, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range kiDocs(kiSubstitute(string(text), vars)) {
			kiCollect(d, kiString(d, "metadata", "namespace"), f, need, provide)
			switch d["kind"] {
			case "ConfigMap":
				data, _ := d["data"].(map[string]any)
				configMaps[kiString(d, "metadata", "namespace")+"/"+kiString(d, "metadata", "name")] = data
			case "HelmRelease":
				r := kiRelease{from: f, name: kiString(d, "metadata", "name"), chart: kiString(d, "spec", "chart", "spec", "chart"), doc: d}
				r.ns = kiString(d, "spec", "targetNamespace")
				if r.ns == "" {
					r.ns = kiString(d, "metadata", "namespace")
				}
				if dir, ok := dirs[r.chart]; ok {
					rel, err := filepath.Rel(root, dir)
					if err != nil {
						t.Fatal(err)
					}
					r.dir = filepath.ToSlash(rel)
				}
				releases = append(releases, r)
			}
		}
	}

	readersSeen, othersSeen := map[int]bool{}, map[int]bool{}
	uncovered := map[string][]string{}
	rendered := 0
	for _, r := range releases {
		from := fmt.Sprintf("%s (%s)", r.name, r.from)
		defaults := map[string]any{}
		templates := map[string]string{}
		if r.dir != "" {
			raw, err := fs.ReadFile(repo, path.Join(r.dir, "values.yaml"))
			if err == nil {
				// As helm loads it: a repeated key keeps its last value
				// (yaml.v3 refuses the file).
				if err := sigsyaml.Unmarshal(raw, &defaults); err != nil {
					t.Fatalf("%s/values.yaml: %v", r.dir, err)
				}
			}
			templates = kiTemplates(t, repo, r.dir)
		} else if r.chart != "" {
			t.Logf("%s: its chart %q is not a chart of platform/ or products/: only the release's values are read", from, r.chart)
		}
		// What the release gives the chart: each valuesFrom ConfigMap the kit
		// holds, then spec.values.
		given := map[string]any{}
		var standIns []string
		list, _ := ftbDig(r.doc, "spec", "valuesFrom").([]any)
		for _, x := range list {
			kind, name, target := kiString(x, "kind"), kiString(x, "name"), kiString(x, "targetPath")
			key := kiString(x, "valuesKey")
			if key == "" {
				key = "values.yaml"
			}
			data, held := configMaps[kiString(r.doc, "metadata", "namespace")+"/"+name]
			text, isText := data[key].(string)
			if kind != "ConfigMap" || !held || !isText {
				t.Logf("%s: valuesFrom %s %s (key %s) is not in the kit: the test cannot see its values", from, kind, name, key)
				if target != "" {
					standIns = append(standIns, target)
				}
				continue
			}
			if target != "" {
				kiSet(given, target, text)
				continue
			}
			var v map[string]any
			if err := yaml.Unmarshal([]byte(text), &v); err != nil {
				t.Errorf("%s: valuesFrom ConfigMap %s key %s: %v", from, name, key, err)
				continue
			}
			given = kiMerge(given, v)
		}
		spec, _ := ftbDig(r.doc, "spec", "values").(map[string]any)
		given = kiMerge(given, ftbWithoutBareVariables(spec))
		values := kiMerge(defaults, given)

		if kiRendered[r.chart] {
			kiRender(t, bin, root, r, given, standIns, from, need, provide)
			rendered++
			continue
		}

		for i, k := range kiReaders {
			if k.chart != r.chart {
				continue
			}
			off := ""
			for _, g := range k.gates {
				if !kiHolds(kiAt(values, g.path), g.want) {
					off = fmt.Sprintf("%s is %v, not %s", g.path, kiAt(values, g.path), g.want)
					break
				}
			}
			if off != "" {
				t.Logf("%s: %s is off (%s)", from, k.path, off)
				continue
			}
			names := []string{}
			if s, _ := kiAt(values, k.path).(string); s != "" {
				names = append(names, s)
			} else {
				names = kiTemplateDefaults(templates, k.path)
			}
			if len(names) == 0 {
				t.Logf("%s: %s names no issuer", from, k.path)
				continue
			}
			readersSeen[i] = true
			kind := "ClusterIssuer"
			if k.kindPath != "" {
				if s, _ := kiAt(values, k.kindPath).(string); s == "Issuer" {
					kind = "Issuer"
				}
			}
			for _, n := range names {
				key := "ClusterIssuer/" + n
				if kind == "Issuer" {
					key = "Issuer/" + r.ns + "/" + n
				}
				need[key] = append(need[key], fmt.Sprintf("%s: chart %s key %s", from, r.chart, k.path))
			}
		}

		keys := map[string]bool{}
		kiIssuerKeys(values, "", keys)
		kiTemplateKeys(templates, keys)
		for key := range keys {
			if !kiCovered(r.chart, key, readersSeen, othersSeen) {
				uncovered[r.chart+" "+key] = append(uncovered[r.chart+" "+key], from)
			}
		}
	}

	for _, u := range kiSorted(uncovered) {
		t.Errorf("%s says issuer and is on neither kiReaders nor kiOthers (releases %s): say whether it holds an issuer name", u, strings.Join(uncovered[u], ", "))
	}
	for i, k := range kiReaders {
		if !readersSeen[i] {
			t.Errorf("kiReaders %s %s: no release of the kit has it: the list is stale", k.chart, k.path)
		}
	}
	for i, o := range kiOthers {
		if !othersSeen[i] {
			t.Errorf("kiOthers %s %s: no release of the kit has it: the list is stale", o.chart, o.path)
		}
	}
	missing := 0
	for _, k := range kiSorted(need) {
		if provide[k] && !strings.HasSuffix(k, "/") {
			continue
		}
		missing++
		for _, w := range need[k] {
			t.Errorf("%s names the issuer %s, which no ClusterIssuer or Issuer of the kit provides", w, k)
		}
	}
	t.Logf("%d releases, %d rendered whole; %d issuers named %v, %d provided %v, %d missing", len(releases), rendered, len(need), kiSorted(need), len(provide), kiSorted(provide), missing)
	if rendered != len(kiRendered) || len(provide) == 0 {
		t.Errorf("rendered %d of the %d charts that provide the issuers, %d issuers found: the test measured nothing", rendered, len(kiRendered), len(provide))
	}
}

func kiSorted[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// kiRender renders one chart of kiRendered with what its release gives it.
func kiRender(t *testing.T, bin, root string, r kiRelease, given map[string]any, standIns []string, from string, need map[string][]string, provide map[string]bool) {
	t.Helper()
	if r.dir == "" {
		t.Errorf("%s: its chart %q is not a chart of platform/ or products/", from, r.chart)
		return
	}
	values, err := ftbWithStandIns(given, standIns)
	if err != nil {
		t.Errorf("%s: %v", from, err)
		return
	}
	text, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), r.name+".yaml")
	if err := os.WriteFile(file, []byte(ftbSubstitute(string(text))), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, filepath.FromSlash(r.dir))
	ftbChartDeps(t, bin, dir)
	var stdout, stderr bytes.Buffer
	cmd := &exec.Cmd{
		Path: bin,
		Args: []string{"helm", "template", r.name, dir, "--namespace", r.ns, "-f", file,
			"--api-versions", "cert-manager.io/v1", "--api-versions", "cert-manager.io/v1/Certificate",
			"--api-versions", "cert-manager.io/v1/ClusterIssuer", "--api-versions", "gateway.networking.k8s.io/v1"},
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if err := cmd.Run(); err != nil {
		t.Errorf("%s: helm template %s: %v\n%s", from, dir, err, stderr.String())
		return
	}
	for _, d := range kiDocs(stdout.String()) {
		kiCollect(d, r.ns, from, need, provide)
	}
}

// TestKitIssuers_EveryNamedIssuerIsProvided fails on each issuer the kit names
// (its raw objects and the declared chart keys) that no ClusterIssuer or
// Issuer of the kit provides, in both passes; the file's comment says what it
// reads and what it cannot see.
func TestKitIssuers_EveryNamedIssuerIsProvided(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	repo := os.DirFS(root)
	raw, err := fs.ReadFile(repo, "tests/fixtures/variables/today.env")
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			base[k] = v
		}
	}
	dirs := ftbChartDirs(t, root)
	for _, p := range kiPasses {
		t.Run(p.name, func(t *testing.T) {
			vars := map[string]string{}
			for _, m := range []map[string]string{base, kiOverrides, p.vars} {
				for k, v := range m {
					vars[k] = v
				}
			}
			kiRun(t, bin, root, repo, dirs, vars)
		})
	}
}
