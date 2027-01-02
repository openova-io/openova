package bootstrapkit

// Which bucket and which key each reader of the platform's object store uses.
// Where the store is the kit's own (slot 18), its chart makes one bucket and one
// key for each purpose and the ConfigMap flux-system/object-storage-purposes
// names them; a pack switches the slots to it with OBJECT_STORAGE_PURPOSES_MAP.
// Where a cloud or an owner brings the store, every slot keeps the one bucket
// and the one key pair of the Secret flux-system/object-storage.

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
)

const (
	spMapFile = ppTree + "/bootstrap-secrets/object-storage-purposes.yaml"
	spMapName = "${OBJECT_STORAGE_PURPOSES_MAP:=object-storage-purposes-unused}"
)

// spReaders are the releases of the kit that read or write the platform's
// object store, with the purposes of each.
var spReaders = map[string][]string{
	"bp-openbao":           {"secret-store-snapshots"},
	"bp-gitea":             {"database-archives"},
	"bp-powerdns":          {"database-archives"},
	"bp-powerdns-admin":    {"database-archives"},
	"bp-catalyst-platform": {"database-archives"},
	"bp-chargeback":        {"database-archives"},
	"bp-notification":      {"database-archives"},
	"bp-postgres-shared":   {"database-archives"},
	"bp-postgres-shared-b": {"database-archives"},
	"bp-postgres-shared-c": {"database-archives"},
	"bp-cnpg-pair":         {"database-archives"},
	"bp-ops-records":       {"database-archives"},
	"bp-kagent":            {"database-archives"},
	"bp-harbor":            {"database-archives", "registry"},
	"bp-velero":            {"cluster-backups"},
}

// spGiven is the Secret flux-system/object-storage of an installation.
var spGiven = map[string]string{
	"s3-bucket": "the-given-bucket", "s3-endpoint": "https://store.example.org", "s3-region": "region-1",
	"s3-access-key": "THE-GIVEN-ACCESS-KEY", "s3-secret-key": "the-given-secret-key",
}

// spReleases are the releases of the kit by name.
func spReleases(t *testing.T, tree fstest.MapFS) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for name := range tree {
		if filepath.Dir(name) != ppKit || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		docs, err := ppReadDocs(tree, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, d := range docs {
			if d["kind"] == "HelmRelease" {
				out[fmt.Sprint(ppGet(d, "metadata", "name"))] = d
			}
		}
	}
	return out
}

func spEntries(d map[string]any) []map[string]any {
	var out []map[string]any
	list, _ := ppGet(d, "spec", "valuesFrom").([]any)
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// spNames is the data of the ConfigMap object-storage-purposes.
func spNames(t *testing.T, tree fstest.MapFS) map[string]string {
	t.Helper()
	docs, err := ppReadDocs(tree, spMapFile)
	if err != nil || len(docs) != 1 || stID(docs[0]) != "ConfigMap flux-system/object-storage-purposes" {
		t.Fatalf("%s does not hold the ConfigMap flux-system/object-storage-purposes alone: %v", spMapFile, err)
	}
	out := map[string]string{}
	data, _ := docs[0]["data"].(map[string]any)
	for k, v := range data {
		s, ok := v.(string)
		if !ok {
			t.Errorf("%s: %s is no text", spMapFile, k)
		}
		out[k] = s
	}
	return out
}

// spChartReaders are the purposes of the store's chart with their readers.
func spChartReaders(t *testing.T) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(sdChart), "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		PurposeKeys struct {
			Purposes map[string]struct {
				Readers []string `yaml:"readers"`
			} `yaml:"purposes"`
		} `yaml:"purposeKeys"`
	}
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for p, s := range v.PurposeKeys.Purposes {
		out[p] = s.Readers
	}
	return out
}

// Slot 18 takes the address of the platform's store and no login: its
// administrator's key is its own, and nothing of the kit names it.
func TestStoreLogin_TheStoreTakesTheAddressAlone(t *testing.T) {
	tree := ppRead(t)
	release := spReleases(t, tree)["bp-seaweedfs"]
	want := []map[string]any{{"kind": "Secret", "name": "object-storage", "valuesKey": "s3-endpoint",
		"targetPath": "purposeKeys.platformEndpoint", "optional": true}}
	if got := spEntries(release); !reflect.DeepEqual(got, want) {
		t.Errorf("slot 18 reads\n%v\nwant\n%v", got, want)
	}
	login := regexp.MustCompile(`SEAWEEDFS_LOGIN_SECRET|seaweedfs-s3-secret`)
	for name, f := range tree {
		for line := range strings.Lines(string(f.Data)) {
			if code, _, _ := strings.Cut(line, "#"); login.MatchString(code) {
				t.Errorf("%s: %s", name, strings.TrimSpace(line))
			}
		}
	}
	if got := ppGet(release, "spec", "values", "seaweedfs", "s3"); got != nil {
		t.Errorf("slot 18 sets seaweedfs.s3: %v", got)
	}
}

// The names of the ConfigMap are those the store's chart makes, the switch names
// no ConfigMap by default, and each slot reads the entries of its purpose alone.
func TestStorePurposes_TheSlotsReadTheNamesOfTheChart(t *testing.T) {
	tree := ppRead(t)
	names, chart := spNames(t, tree), spChartReaders(t)
	want, used := map[string]string{"SECRETS_ARE_MADE": "true"}, map[string]bool{}
	for _, purposes := range spReaders {
		for _, p := range purposes {
			if _, ok := chart[p]; !ok {
				t.Errorf("the store's chart makes no purpose %s", p)
			}
			key := strings.ToUpper(strings.ReplaceAll(p, "-", "_"))
			want[key+"_BUCKET"], want[key+"_SECRET"] = "kit-"+p, "object-storage-"+p
		}
	}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("%s holds\n%v\nwant\n%v", spMapFile, names, want)
	}
	unused := regexp.MustCompile(`(?m)^\s*name:\s*"?object-storage-purposes-unused"?\s*$`)
	for name, f := range tree {
		if unused.Match(f.Data) {
			t.Errorf("%s makes the object that the unset switch names", name)
		}
	}

	suffix := regexp.MustCompile(`_(BUCKET|SECRET)$`)
	for name, d := range spReleases(t, tree) {
		var login, own bool
		set := map[string]bool{}
		for _, e := range spEntries(d) {
			path, key := fmt.Sprint(e["targetPath"]), fmt.Sprint(e["valuesKey"])
			switch e["name"] {
			case "object-storage":
				login = login || key != "s3-endpoint" && key != "s3-region"
				if set[path] {
					t.Errorf("%s: %s of Secret object-storage comes after the entry of the purpose, so it wins", name, path)
				}
			case spMapName:
				own, set[path], used[key] = true, true, true
				if e["kind"] != "ConfigMap" || e["optional"] != true || e["targetPath"] == nil {
					t.Errorf("%s: the entry %v is not an optional target from the ConfigMap", name, e)
				}
				purpose := strings.ToLower(strings.ReplaceAll(suffix.ReplaceAllString(key, ""), "_", "-"))
				if key != "SECRETS_ARE_MADE" && !slices.Contains(spReaders[name], purpose) {
					t.Errorf("%s reads %s, which is not its purpose", name, key)
				}
			}
		}
		if _, listed := spReaders[name]; listed != own || login && !own {
			t.Errorf("%s: in the list of readers %v, reads the given login %v, has the entries of its purpose %v", name, listed, login, own)
		}
	}
	for key := range want {
		if !used[key] {
			t.Errorf("no slot reads %s", key)
		}
	}
}

// Whoever gets a copy of the given login reads the store, so it is a reader of a
// purpose too. The reflector's list names it, and no list of this file: a new
// database turns this red before its slot has one line of a purpose. A slot gets
// the login in no other way than the one the test above reads.
func TestStorePurposes_WhoeverGetsTheGivenLoginHasAPurpose(t *testing.T) {
	tree := ppRead(t)
	docs, err := ppReadDocs(tree, ppTree+"/bootstrap-secrets/object-storage.yaml")
	if err != nil || len(docs) != 1 || stID(docs[0]) != "Secret flux-system/object-storage" {
		t.Fatalf("the Secret flux-system/object-storage is not in its file: %v", err)
	}
	var readers []string
	for _, list := range spChartReaders(t) {
		readers = append(readers, list...)
	}
	for _, list := range []string{"reflection-allowed-namespaces", "reflection-auto-namespaces"} {
		names, _ := ppGet(docs[0], "metadata", "annotations", "reflector.v1.k8s.emberstack.com/"+list).(string)
		if len(strings.Split(names, ",")) < 5 {
			t.Errorf("%s names %q: the reader of the list is broken", list, names)
		}
		for ns := range strings.SplitSeq(names, ",") {
			if !slices.Contains(readers, ns) {
				t.Errorf("%s gets the given login (%s) and the key of no purpose: name it in purposeKeys of the store's chart", ns, list)
			}
		}
	}
	login := regexp.MustCompile(`OBJECT_STORAGE_(BUCKET|ACCESS_KEY|SECRET_KEY)|^object-storage$`)
	var walk func(slot string, v any)
	walk = func(slot string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if k != "capability" { // the capability has the name of the Secret
					walk(slot, x)
				}
			}
		case []any:
			for _, x := range v {
				walk(slot, x)
			}
		case string:
			if login.MatchString(v) {
				t.Errorf("%s writes the given login into its values: %q", slot, v)
			}
		}
	}
	for name, d := range spReleases(t, tree) {
		walk(name, ppGet(d, "spec", "values"))
	}
}

// Nothing slot 18 waits for waits itself for a database whose key slot 18 makes.
func TestStorePurposes_TheStoreWaitsForNoReader(t *testing.T) {
	releases := spReleases(t, ppRead(t))
	seen, next := map[string]bool{}, []string{"bp-seaweedfs"}
	for len(next) > 0 {
		name := next[0]
		next = next[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		if slices.Contains(spReaders[name], "database-archives") {
			t.Errorf("slot 18 waits for %s, whose database waits for the key that slot 18 makes", name)
		}
		list, _ := ppGet(releases[name], "spec", "dependsOn").([]any)
		for _, e := range list {
			m, _ := e.(map[string]any)
			next = append(next, fmt.Sprint(m["name"]))
		}
	}
	if len(seen) < 5 {
		t.Errorf("slot 18 waits for %v only: the reader is broken", slices.Collect(maps.Keys(seen)))
	}
}

// spModule is the code of a pack's module, without its comments.
func spModule(t *testing.T, pack string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "infra", "providers", pack, "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s: module files %v, %v", pack, files, err)
	}
	var code strings.Builder
	for _, file := range files {
		b, err := os.ReadFile(file) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(b)) {
			before, _, _ := strings.Cut(strings.TrimRight(line, "\n"), "#")
			code.WriteString(before + "\n")
		}
	}
	return code.String()
}

// A pack names all three switches or none, with the names the kit has, and its
// kit installs the store. An overlay sets none: whether the store is the kit's
// own is known only when the module runs.
func TestStorePurposes_ThePackSwitchesWithTheStoreInItsKit(t *testing.T) {
	tree := ppRead(t)
	want := map[string]string{
		"OBJECT_STORAGE_PURPOSES_MAP": "object-storage-purposes",
		"STATE_BACKEND_BUCKET":        "kit-infrastructure-state",
		"STATE_BACKEND_SECRET":        "object-storage-infrastructure-state",
	}
	if _, ok := spChartReaders(t)["infrastructure-state"]; !ok {
		t.Error("the store's chart makes no purpose infrastructure-state")
	}
	var switched []string
	for _, pack := range stPacks(tree) {
		got, code, data := map[string]string{}, spModule(t, pack), porRead(t, pack).data
		for key := range want {
			if v, set := data[key]; set {
				t.Errorf("%s: the overlay sets %s to %q", pack, key, v)
			}
			if m := regexp.MustCompile(key + `\s*=\s*"([^"]*)"`).FindStringSubmatch(code); m != nil {
				got[key] = m[1]
			} else if strings.Contains(code, key) {
				t.Errorf("%s: the module names %s and gives it no plain text", pack, key)
			}
		}
		if len(got) == 0 {
			continue
		}
		switched = append(switched, pack)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the module writes %v, want %v", pack, got, want)
		}
		if kit, own := tree[ppProviders+"/"+pack+"/kit/kustomization.yaml"]; own && !strings.Contains(string(kit.Data), "18-seaweedfs.yaml") {
			t.Errorf("%s: the module switches to keys that no store of its kit makes", pack)
		}
	}
	if !reflect.DeepEqual(switched, []string{"given-server"}) {
		t.Errorf("the packs %v switch to the kit's own store, want given-server alone", switched)
	}
}

// spFound is what the objects of a render say about the store.
type spFound struct {
	Secrets map[string][]string // Secret name -> namespaces that read it
	Buckets []string
	Given   bool // a value of the key pair the installation was given
}

var (
	spSecret = regexp.MustCompile(`^(object-storage(-[a-z-]+)?|(harbor|velero)-objectstorage-credentials)$`)
	spBucket = regexp.MustCompile(`\b(the-given-bucket|kit-(cluster-backups|database-archives|registry|secret-store-snapshots|infrastructure-state|repository-bundles))\b`)
)

func spScan(docs []map[string]any, release string) spFound {
	out := spFound{Secrets: map[string][]string{}}
	var ns string
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				walk(k, x)
			}
		case []any:
			for _, x := range v {
				walk(key, x)
			}
		case string:
			if (key == "name" || key == "secretName") && spSecret.MatchString(v) && !slices.Contains(out.Secrets[v], ns) {
				out.Secrets[v] = append(out.Secrets[v], ns)
			}
			for _, b := range spBucket.FindAllString(v, -1) {
				if !slices.Contains(out.Buckets, b) {
					out.Buckets = append(out.Buckets, b)
				}
			}
			out.Given = out.Given || strings.Contains(v, spGiven["s3-access-key"]) || strings.Contains(v, spGiven["s3-secret-key"])
		}
	}
	for _, d := range docs {
		ns = release
		if n, ok := ppGet(d, "metadata", "namespace").(string); ok && n != "" {
			ns = n
		}
		for k, v := range d {
			if k != "metadata" {
				walk(k, v)
			}
		}
	}
	slices.Sort(out.Buckets)
	return out
}

// Every release that uses the store is rendered for both kinds of installation.
// On the kit's own store each reads the bucket and the key of its purposes and
// nothing of the login the installation was given, and its namespace is one of
// the purpose's readers. With a store outside each reads what it was given and
// no name of a purpose.
func TestStorePurposes_RenderOfBothKindsOfInstallation(t *testing.T) {
	helmBin := sdHelm(t)
	tree, dirs := ppRead(t), ftbChartDirs(t, repoRoot(t))
	names, chart, releases := spNames(t, tree), spChartReaders(t), spReleases(t, tree)
	for _, name := range slices.Sorted(maps.Keys(spReaders)) {
		d := releases[name]
		text := func(keys ...string) string { s, _ := ppGet(d, keys...).(string); return s }
		r := ftbRelease{Name: name, Chart: text("spec", "chart", "spec", "chart"),
			ReleaseName: text("spec", "releaseName"), Namespace: text("spec", "targetNamespace")}
		r.Values, _ = ppGet(d, "spec", "values").(map[string]any)
		var given, own []string
		if name == "bp-catalyst-platform" {
			// Its own database comes with the marketplace, which the kit switches on
			// in the ConfigMap catalyst-platform-defaults.
			given = append(given, "ingress.marketplace.enabled=true")
		}
		for _, e := range spEntries(d) {
			path, key := fmt.Sprint(e["targetPath"]), fmt.Sprint(e["valuesKey"])
			switch {
			case e["targetPath"] == nil:
			case e["name"] == "object-storage":
				given = append(given, path+"="+spGiven[key])
			case e["name"] == spMapName:
				own = append(own, path+"="+names[key])
			default:
				r.StandIns = append(r.StandIns, path)
			}
		}
		dir, ok := dirs[r.Chart]
		if !ok {
			t.Errorf("%s: its chart %q is no chart of platform/ or products/", name, r.Chart)
			continue
		}
		ftbChartDeps(t, helmBin, dir)

		docs, err := ftbRender(t, helmBin, dir, r, 0, append(slices.Clone(given), own...)...)
		if err != nil {
			t.Errorf("%s with the kit's own store: %v", name, err)
			continue
		}
		var secrets, buckets []string
		for _, p := range spReaders[name] {
			secrets, buckets = append(secrets, "object-storage-"+p), append(buckets, "kit-"+p)
		}
		got := spScan(docs, r.Namespace)
		if s := slices.Sorted(maps.Keys(got.Secrets)); !slices.Equal(s, secrets) || !slices.Equal(got.Buckets, buckets) || got.Given {
			t.Errorf("%s with the kit's own store reads the Secrets %v and the buckets %v, want %v and %v; it holds the given login: %v", name, s, got.Buckets, secrets, buckets, got.Given)
		}
		for s, at := range got.Secrets {
			for _, ns := range at {
				if !slices.Contains(chart[strings.TrimPrefix(s, "object-storage-")], ns) {
					t.Errorf("%s reads %s in namespace %s, which gets no copy of it", name, s, ns)
				}
			}
		}

		docs, err = ftbRender(t, helmBin, dir, r, 0, given...)
		if err != nil {
			t.Errorf("%s with a store outside: %v", name, err)
			continue
		}
		got = spScan(docs, r.Namespace)
		if !slices.Equal(got.Buckets, []string{"the-given-bucket"}) || len(got.Secrets) != 1 {
			t.Errorf("%s with a store outside reads the Secrets %v and the buckets %v, want one and the given one", name, got.Secrets, got.Buckets)
		}
		for s := range got.Secrets {
			if s != "object-storage" && !strings.HasSuffix(s, "-objectstorage-credentials") {
				t.Errorf("%s with a store outside reads %s", name, s)
			}
		}
	}
}

// The state of the infrastructure changes its bucket and its Secret together.
func TestStorePurposes_TheStateOfTheInfrastructure(t *testing.T) {
	root := repoRoot(t)
	paths := []string{ppTree + "/infrastructure/base", ppTree + "/infrastructure/providers/base"}
	reBucket := regexp.MustCompile(`(?m)^\s*bucket\s*=\s*"([^"]*)"`)
	reSecret := regexp.MustCompile(`(?m)(?:name|reload): (object-storage\S*)$`)
	state := func(extra map[string]string) (bucket string, secrets []string) {
		vars := maps.Clone(cldToday(t, root))
		vars["OBJECT_STORAGE_BUCKET"] = "the-given-bucket"
		maps.Copy(vars, extra)
		for _, o := range cldObjects(t, root, paths, vars) {
			if conf, ok := ppGet(o.applied, "spec", "configuration").(string); ok {
				if m := reBucket.FindStringSubmatch(conf); m != nil {
					bucket = m[1]
				}
			}
			if o.applied["kind"] != "DeploymentRuntimeConfig" {
				continue
			}
			b, err := yaml.Marshal(o.applied)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range reSecret.FindAllStringSubmatch(string(b), -1) {
				secrets = append(secrets, m[1])
			}
		}
		return bucket, secrets
	}
	bucket, secrets := state(nil)
	if bucket != "the-given-bucket" || !slices.Equal(secrets, slices.Repeat([]string{"object-storage"}, 3)) {
		t.Errorf("with a store outside the state is in %q with the Secrets %v", bucket, secrets)
	}
	const secret = spStateSecret
	bucket, secrets = state(map[string]string{"STATE_BACKEND_BUCKET": "kit-infrastructure-state", "STATE_BACKEND_SECRET": secret})
	if bucket != "kit-infrastructure-state" || !slices.Equal(secrets, slices.Repeat([]string{secret}, 3)) {
		t.Errorf("with the kit's own store the state is in %q with the Secrets %v", bucket, secrets)
	}
	// sovereign-ops moves the state at the cutover with the same key pair: it may
	// read that one Secret of the namespace and no other.
	var may []string
	for _, o := range cldObjects(t, root, paths, cldToday(t, root)) {
		if o.applied["kind"] != "Role" || ppGet(o.applied, "metadata", "name") != "sovereign-ops-infrastructure-state" {
			continue
		}
		b, err := yaml.Marshal([]any{ppGet(o.applied, "metadata", "namespace"), o.applied["rules"]})
		if err != nil {
			t.Fatal(err)
		}
		may = append(may, strings.Join(strings.Fields(string(b)), " "))
	}
	want := `- crossplane-system - - apiGroups: - "" resourceNames: - ` + secret + ` resources: - secrets verbs: - get`
	if !slices.Equal(may, []string{want}) {
		t.Errorf("sovereign-ops may read %q, want %q", may, want)
	}
}

// The store's namespace is under default deny, so a key is of use only to a Pod
// that the ingress of allow-seaweedfs admits. The ring tests judge the rule by
// their edges; here every reader has one: each namespace that gets a copy of a
// purpose's Secret, and each Pod of sovereign-ops that opens the state of the
// infrastructure with a login it reads itself.
func TestStorePurposes_EveryReaderReachesTheStore(t *testing.T) {
	edges := map[string]bool{}
	for _, e := range n163Edges {
		if e.to == "seaweedfs" && e.port == 8333 {
			edges[e.from] = true
		}
	}
	for _, e := range slices.Concat(n164Edges, n165Edges) {
		if e.to == "seaweedfs" && e.port == 8333 {
			edges[e.from] = true
		}
	}
	for purpose, readers := range spChartReaders(t) {
		for _, ns := range readers {
			found := false
			for from := range edges {
				found = found || from == ns || strings.HasPrefix(from, ns+"/")
			}
			if !found {
				t.Errorf("%s reads %s; no edge of a ring test takes a Pod of it to the S3 gateway", ns, purpose)
			}
		}
	}
	root := repoRoot(t)
	// A Pod opens the state when it passes spStateFlag, whatever its account is
	// called; that account then needs the state's own key pair too.
	var pods []string
	objects := cldObjects(t, root, []string{ppTree + "/infrastructure/base"}, cldToday(t, root))
	may := spStateAccounts(t, objects)
	for _, o := range objects {
		template := ppGet(o.applied, "spec", "template")
		if o.applied["kind"] == "CronJob" {
			template = ppGet(o.applied, "spec", "jobTemplate", "spec", "template")
		}
		pod, ok := template.(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(pod), spStateFlag) {
			continue
		}
		pods = append(pods, fmt.Sprint(ppGet(o.applied, "metadata", "name")))
		if account := fmt.Sprintf("%v/%v", ppGet(o.applied, "metadata", "namespace"), ppGet(pod, "spec", "serviceAccountName")); !may[account] {
			t.Errorf("%s opens the state as %s, which may not read %s/%s: where the store is the kit's own the run ends there", stID(o.applied), account, spStateNamespace, spStateSecret)
		}
		from := fmt.Sprintf("%v/app.kubernetes.io/name=%v", ppGet(o.applied, "metadata", "namespace"), ppGet(pod, "metadata", "labels", "app.kubernetes.io/name"))
		if !edges[from] {
			t.Errorf("%s: no edge of a ring test takes its Pod (%s) to the S3 gateway", stID(o.applied), from)
		}
	}
	// The name of the Job on request ends in the value that asks for it.
	for _, known := range []string{"credential-rotation", "credential-rotation-", "cloud-key-replacement", "cloud-watch"} {
		if !slices.ContainsFunc(pods, func(pod string) bool {
			return pod == known || strings.HasSuffix(known, "-") && strings.HasPrefix(pod, known)
		}) {
			t.Errorf("the workloads of the kit's infrastructure that open the state are %v, without %s: the search finds too little", pods, known)
		}
	}
	steps, account := spStateSteps(t, root)
	if !may[account] {
		t.Errorf("the steps %v open the state as %s, which may not read %s/%s", steps, account, spStateNamespace, spStateSecret)
	}
	for _, step := range steps {
		if !edges["catalyst/cutover.openova.io/step="+step] {
			t.Errorf("no edge of a ring test takes the Pod of step %s to the S3 gateway", step)
		}
	}
	for _, known := range []string{"ownership-pivot", "parent-release"} {
		if !slices.Contains(steps, known) {
			t.Errorf("the steps of the cutover that open the state are %v, without %s: the search finds too little", steps, known)
		}
	}
}

// spStateFlag is the flag of every command of sovereign-ops that opens the state
// of the infrastructure. Where the store is the kit's own, the command reads the
// Secret spStateSecret instead of the one the flag names.
const (
	spStateFlag      = "--bucket-credentials-secret"
	spStateNamespace = "crossplane-system"
	spStateSecret    = "object-storage-infrastructure-state"
)

// spStateAccounts are the service accounts, as namespace/name, that a Role among
// objects lets read the state's own key pair.
func spStateAccounts(t *testing.T, objects []cldObject) map[string]bool {
	t.Helper()
	type rbac struct {
		Kind     string
		Metadata struct{ Name, Namespace string }
		Rules    []struct {
			Resources     []string
			ResourceNames []string `yaml:"resourceNames"`
			Verbs         []string
		}
		RoleRef  struct{ Kind, Name string } `yaml:"roleRef"`
		Subjects []struct{ Kind, Name, Namespace string }
	}
	roles, accounts := map[string]bool{}, map[string]bool{}
	var bindings []rbac
	for _, o := range objects {
		if kind := o.applied["kind"]; kind != "Role" && kind != "RoleBinding" || ppGet(o.applied, "metadata", "namespace") != spStateNamespace {
			continue
		}
		b, err := yaml.Marshal(o.applied)
		if err != nil {
			t.Fatal(err)
		}
		var r rbac
		if err := yaml.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		if r.Kind == "RoleBinding" {
			bindings = append(bindings, r)
			continue
		}
		for _, rule := range r.Rules {
			if slices.Contains(rule.Resources, "secrets") && slices.Contains(rule.ResourceNames, spStateSecret) && slices.Contains(rule.Verbs, "get") {
				roles[r.Metadata.Name] = true
			}
		}
	}
	for _, b := range bindings {
		for _, s := range b.Subjects {
			if b.RoleRef.Kind == "Role" && roles[b.RoleRef.Name] && s.Kind == "ServiceAccount" {
				accounts[s.Namespace+"/"+s.Name] = true
			}
		}
	}
	return accounts
}

// spStateSteps are the steps of the cutover that get the login of the state:
// each file of its chart, the tests aside, that passes the flag to a command.
// account is the one they all run as.
func spStateSteps(t *testing.T, root string) (steps []string, account string) {
	t.Helper()
	chart := filepath.Join(root, "platform", "self-sovereign-cutover", "chart")
	name := regexp.MustCompile(`(?m)^  stepName: (\S+)$`)
	err := filepath.WalkDir(chart, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == filepath.Join(chart, "tests") {
				return filepath.SkipDir
			}
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // a chart file of this repository
		if err != nil || !strings.Contains(string(b), spStateFlag) {
			return err
		}
		m := name.FindAllStringSubmatch(string(b), -1)
		if len(m) != 1 {
			t.Errorf("%s passes %s and names %d steps, want one: no edge can be asked for its Pod", path, spStateFlag, len(m))
			return nil
		}
		if !strings.Contains(string(b), "serviceAccountName: {{ .Values.ownershipPivot.serviceAccountName }}\n") {
			t.Errorf("%s does not run as the account of ownershipPivot: its right to the state is not asked for", path)
		}
		steps = append(steps, m[0][1])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(chart, "values.yaml")) //nolint:gosec // the chart's own values
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	return steps, fmt.Sprintf("catalyst/%v", ppGet(values, "ownershipPivot", "serviceAccountName"))
}
