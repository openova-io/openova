package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The parent's constants come from the image's defaults file when user data
// omits them; user data overrides them; a key in neither is refused.

// userDataVariables is the end of the constants line when the three schema
// variables come from user data, as they do in every layout.
const userDataVariables = ", variables.GITOPS_REPO_URL from user data, variables.REGISTRY_PATH_CHARTS from user data, variables.REGISTRY_PATH_RELEASE from user data"

// putDefaults writes the image's defaults file under root.
func putDefaults(t *testing.T, root string, d map[string]any) {
	t.Helper()
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, defaultsFile, string(data))
}

// dropConstants removes the parent's constants from user data.
func dropConstants(v Values) {
	delete(v, "catalyst_api_url")
	delete(v, "registry_pull_user")
	for _, k := range append([]string{"ORIGIN_REGISTRY_HOST"}, schemaVariables...) {
		delete(v["variables"].(map[string]any), k)
	}
}

// constantsLine is the log line that names the source of each constant.
func constantsLine(t *testing.T, log string) string {
	t.Helper()
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, "[firstboot] parent's constants: ") {
			return l
		}
	}
	t.Fatalf("no line names the sources of the parent's constants:\n%s", log)
	return ""
}

func TestDefaultsUsedWhenUserDataLacksTheKeys(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, _, log := newTestBoot(t, srv.URL, dropConstants)
	putDefaults(t, b.root, map[string]any{"catalyst_api_url": srv.URL, "registry_pull_user": "robot$example-pull", "ghcr_pull_user": "example-release-bot",
		"variables": map[string]any{"ORIGIN_REGISTRY_HOST": "origin.example.test", "GITOPS_REPO_URL": "http://git.example.test/packs",
			"REGISTRY_PATH_CHARTS": "charts", "REGISTRY_PATH_RELEASE": "charts/release"}})
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	// The variables file the steps write holds the image's repository address
	// and release source.
	env, err := os.ReadFile(filepath.Join(b.root, "/var/lib/catalyst/variables.env"))
	for _, l := range []string{"GITOPS_REPO_URL=http://git.example.test/packs\n", "REGISTRY_PATH_CHARTS=charts\n", "REGISTRY_PATH_RELEASE=charts/release\n"} {
		if err != nil || !bytes.Contains(env, []byte(l)) {
			t.Errorf("variables.env lacks %q: %v", l, err)
		}
	}
	if got := b.v.Str("catalyst_api_url"); got != srv.URL {
		t.Errorf("catalyst_api_url %q, want the image's", got)
	}
	if got := b.v.Str("registry_pull_user"); got != "robot$example-pull" {
		t.Errorf("registry_pull_user %q, want the image's", got)
	}
	if got := b.v.Vars()["ORIGIN_REGISTRY_HOST"]; got != "origin.example.test" {
		t.Errorf("ORIGIN_REGISTRY_HOST %q, want the image's", got)
	}
	// The steps used the default: the node's registry configuration names the
	// image's pull user.
	reg, err := os.ReadFile(filepath.Join(b.root, "/etc/rancher/k3s/registries.yaml"))
	if err != nil || !bytes.Contains(reg, []byte("robot$example-pull")) {
		t.Errorf("registries.yaml does not name the image's pull user: %v", err)
	}
	want := "[firstboot] parent's constants: catalyst_api_url from the image, registry_pull_user from the image, ghcr_pull_user from the image" +
		", variables.ORIGIN_REGISTRY_HOST from the image, variables.GITOPS_REPO_URL from the image, variables.REGISTRY_PATH_CHARTS from the image" +
		", variables.REGISTRY_PATH_RELEASE from the image"
	if got := constantsLine(t, log.String()); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, value := range []string{"robot$example-pull", "origin.example.test", "example-release-bot"} {
		if strings.Contains(log.String(), value) {
			t.Errorf("the log holds the value %q", value)
		}
	}
	if strings.Contains(constantsLine(t, log.String()), srv.URL) {
		t.Error("the constants line holds the API address")
	}
}

func TestUserDataOverridesTheDefaults(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, _, log := newTestBoot(t, srv.URL, func(v Values) { v["registry_pull_user"], v["ghcr_pull_user"] = "robot$user-data", "user-data-bot" })
	src, err := LoadValues(b.values)
	if err != nil {
		t.Fatal(err)
	}
	userOrigin := src.Vars()["ORIGIN_REGISTRY_HOST"]
	if userOrigin == "" {
		t.Fatal("the layout has no origin host to override with")
	}
	putDefaults(t, b.root, map[string]any{"catalyst_api_url": "https://console.example.test/x", "registry_pull_user": "robot$image",
		"ghcr_pull_user": "image-bot", "variables": map[string]any{"ORIGIN_REGISTRY_HOST": "image.example.test"}})
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if b.v.Str("catalyst_api_url") != srv.URL || b.v.Str("registry_pull_user") != "robot$user-data" || b.v.Str("ghcr_pull_user") != "user-data-bot" ||
		b.v.Vars()["ORIGIN_REGISTRY_HOST"] != userOrigin {
		t.Errorf("user data did not win: %q %q %q %q", b.v.Str("catalyst_api_url"), b.v.Str("registry_pull_user"), b.v.Str("ghcr_pull_user"),
			b.v.Vars()["ORIGIN_REGISTRY_HOST"])
	}
	want := "[firstboot] parent's constants: catalyst_api_url from user data, registry_pull_user from user data, ghcr_pull_user from user data" +
		", variables.ORIGIN_REGISTRY_HOST from user data" + userDataVariables
	if got := constantsLine(t, log.String()); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, value := range []string{"robot$user-data", "robot$image", "user-data-bot", "image-bot", "image.example.test", userOrigin} {
		if strings.Contains(constantsLine(t, log.String()), value) {
			t.Errorf("the constants line holds the value %q", value)
		}
	}
}

func TestMixedSourcesNamedWithoutValues(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, _, log := newTestBoot(t, srv.URL, func(v Values) { delete(v, "registry_pull_user") })
	putDefaults(t, b.root, map[string]any{"catalyst_api_url": "https://console.example.test/x", "registry_pull_user": "robot$image",
		"variables": map[string]any{"ORIGIN_REGISTRY_HOST": "image.example.test"}})
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if b.v.Str("catalyst_api_url") != srv.URL || b.v.Str("registry_pull_user") != "robot$image" || b.v.Vars()["ORIGIN_REGISTRY_HOST"] == "image.example.test" {
		t.Errorf("wrong sources: %q %q %q", b.v.Str("catalyst_api_url"), b.v.Str("registry_pull_user"), b.v.Vars()["ORIGIN_REGISTRY_HOST"])
	}
	want := "[firstboot] parent's constants: catalyst_api_url from user data, registry_pull_user from the image, ghcr_pull_user from neither" +
		", variables.ORIGIN_REGISTRY_HOST from user data" + userDataVariables
	if got := constantsLine(t, log.String()); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, value := range []string{"robot$image", "image.example.test", "console.example.test"} {
		if strings.Contains(log.String(), value) {
			t.Errorf("the log holds the value %q", value)
		}
	}
}

// TestKeyInNeitherRefusedByNameBeforeAnyChange: the API address is in
// neither user data nor the image's defaults; the run is refused naming it,
// before the content check and before any step.
func TestKeyInNeitherRefusedByNameBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, func(v Values) { delete(v, "catalyst_api_url") })
	putDefaults(t, b.root, map[string]any{"registry_pull_user": "robot$image"})
	put(t, b.root, contentVersion, "v0\n")
	before := tree(t, b.root)
	_, err := runBoot(context.Background(), b, "v1")
	const want = "values: missing required keys: catalyst_api_url"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if after := tree(t, b.root); !maps.Equal(before, after) {
		t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	for _, s := range []string{"catalyst_api_url from neither", "FATAL: " + want} {
		if !strings.Contains(log.String(), s) {
			t.Errorf("the log lacks %q:\n%s", s, log)
		}
	}
	if strings.Contains(log.String(), "robot$image") {
		t.Error("the log holds the image's pull user")
	}
}

// TestNoDefaultsFileReadsAsBefore: without the image's file the values are
// exactly the file's and the log names no source.
func TestNoDefaultsFileReadsAsBefore(t *testing.T) {
	for _, name := range layouts(t) {
		p := filepath.Join("testdata", name, "values.json")
		want, err := LoadValues(p)
		if err != nil {
			t.Fatal(err)
		}
		got, sources, err := loadWithDefaults(t.TempDir(), p)
		if err != nil || sources != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, sources %v, equal %v", name, err, sources, reflect.DeepEqual(got, want))
		}
	}
	srv := newLogServer(t, http.StatusOK)
	b, _, log := newTestBoot(t, srv.URL, nil)
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if strings.Contains(log.String(), "parent's constants") {
		t.Error("a run without the defaults file logged sources")
	}
}

func TestDefaultsFileHoldsOnlyTheParentsConstants(t *testing.T) {
	root := t.TempDir()
	putDefaults(t, root, map[string]any{"catalyst_api_url": "https://console.example.test/x", "k3s_server_token": "SECRET-X",
		"variables": map[string]any{"ORIGIN_REGISTRY_HOST": "image.example.test", "RELEASE_PUBLIC_KEY_B64": "SECRET-Y"}})
	vals := filepath.Join("testdata", "huawei-2-secondary", "values.json")
	_, _, err := loadWithDefaults(root, vals)
	const want = "defaults of the image: keys that are not a constant of the parent: k3s_server_token, variables.RELEASE_PUBLIC_KEY_B64"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	put(t, root, defaultsFile, `{"variables": "x"}`)
	if _, _, err := loadWithDefaults(root, vals); err == nil || !strings.Contains(err.Error(), "variables is not an object") {
		t.Errorf("variables not an object: %v", err)
	}
	// No variables object in user data: the default creates it.
	v := Values{}
	src := withDefaults(v, Values{"variables": map[string]any{"ORIGIN_REGISTRY_HOST": "image.example.test"}})
	if v.Vars()["ORIGIN_REGISTRY_HOST"] != "image.example.test" ||
		strings.Join(src, ", ") != "catalyst_api_url from neither, registry_pull_user from neither, ghcr_pull_user from neither, variables.ORIGIN_REGISTRY_HOST from the image"+
			", variables.GITOPS_REPO_URL from neither, variables.REGISTRY_PATH_CHARTS from neither, variables.REGISTRY_PATH_RELEASE from neither" {
		t.Errorf("got %v, sources %v", v, src)
	}
	// A key set empty in user data is user data's.
	v = Values{"registry_pull_user": ""}
	withDefaults(v, Values{"registry_pull_user": "robot$image"})
	if v["registry_pull_user"] != "" {
		t.Errorf("an empty key of user data was overridden: %v", v)
	}
}

// fakePackFiles are the Terraform files of two neutral packs that name the
// pull user, in the order the generation reads them.
var fakePackFiles = []string{
	packsDir + "/packa/day2/pool/main.tf",
	packsDir + "/packa/main.tf",
	packsDir + "/packb/main.tf",
}

// fakeSchema is a variables schema with neutral defaults of schemaVariables.
const fakeSchema = `{"properties": {"GITOPS_REPO_URL": {"type": "string", "default": "http://git.example.test/packs"},
  "REGISTRY_PATH_CHARTS": {"type": "string", "default": "charts"}, "REGISTRY_PATH_RELEASE": {"type": "string", "default": "charts/release"},
  "ORIGIN_REGISTRY_HOST": {"type": "string"}}}`

// fakeVariables is the variables object GenerateDefaults writes for fakeRepo.
const fakeVariables = `"variables":{"GITOPS_REPO_URL":"http://git.example.test/packs","ORIGIN_REGISTRY_HOST":"registry.example.test","REGISTRY_PATH_CHARTS":"charts","REGISTRY_PATH_RELEASE":"charts/release"}`

// fakeReleaseLogin is a pack's definition of the release registry's account,
// with the reference to it the pack's user data carries.
const fakeReleaseLogin = "locals {\n  ghcr_pull_username = \"example-bot\"\n}\nvars = {\n  ghcr_pull_username = local.ghcr_pull_username\n}\n"

// fakeRepo lays out the sources of the defaults with neutral values: the
// parent's source, two packs and the variables schema. Beside them lie files
// that are not read and so may name another user: the packs' shared folder, a
// file of a pack that is not Terraform, a pack's local tool cache and a file
// in the packs' folder.
func fakeRepo(t *testing.T, user string) string {
	t.Helper()
	repo := t.TempDir()
	put(t, repo, parentSource, "package provisioner\n\nfunc parentAPIURL() string {\n\treturn env(\"CATALYST_API_PUBLIC_URL\", \"https://console.example.test/sovereign\")\n}\n\n"+
		"const legacyOriginRegistry = \"https://registry.example.test\"\n")
	for _, f := range fakePackFiles {
		put(t, repo, f, "configs = { \"registry.example.test\" = { auth = { username = \""+user+"\", password = var.harbor_robot_token } } }\n"+fakeReleaseLogin)
	}
	for _, f := range []string{packsDir + "/_shared/main.tf", packsDir + "/packa/notes.md", packsDir + "/packb/.terraform/modules/main.tf", packsDir + "/main.tf"} {
		put(t, repo, f, "username = \"robot$elsewhere\", password = var.harbor_robot_token\nlocals {\n  ghcr_pull_username = \"elsewhere-bot\"\n}\n")
	}
	put(t, repo, packsDir+"/packc/main.tf", "# a pack without a login to the origin registry\n")
	put(t, repo, schemaSource, fakeSchema)
	return repo
}

func TestGenerateDefaultsFromTheSources(t *testing.T) {
	repo := fakeRepo(t, defaultPullUser)
	got, err := GenerateDefaults(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"catalyst_api_url":"https://console.example.test/sovereign","ghcr_pull_user":"example-bot","registry_pull_user":"` + defaultPullUser +
		`",` + fakeVariables + `}` + "\n"
	if string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}

	// A variable of the schema without a string default stops the generation,
	// naming the schema and the variable.
	for _, schema := range []string{
		strings.Replace(fakeSchema, `"default": "charts/release"`, `"description": "x"`, 1),
		strings.Replace(fakeSchema, `"default": "http://git.example.test/packs"`, `"default": 7`, 1),
	} {
		put(t, repo, schemaSource, schema)
		_, err := GenerateDefaults(repo)
		if err == nil || (err.Error() != schemaSource+": REGISTRY_PATH_RELEASE has no default" && err.Error() != schemaSource+": GITOPS_REPO_URL has no default") {
			t.Errorf("a schema variable without a default: %v", err)
		}
	}
	put(t, repo, schemaSource, "not json")
	if _, err := GenerateDefaults(repo); err == nil || !strings.HasPrefix(err.Error(), schemaSource+": ") {
		t.Errorf("a schema that is not JSON: %v", err)
	}
	repo = fakeRepo(t, defaultPullUser)

	// Packs that disagree, a user that is not a literal, a pull user other
	// than the program's, and no pack naming one stop the generation, naming
	// the file or the packs' folder.
	put(t, repo, fakePackFiles[2], "username = \"robot$other\", password = var.harbor_robot_token\n")
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != fakePackFiles[2]+": the pull user differs from the other packs" {
		t.Errorf("disagreeing packs: %v", err)
	}
	put(t, repo, fakePackFiles[2], "username = var.pull_user, password = var.harbor_robot_token\n")
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != fakePackFiles[2]+": the pull user of the origin registry is not a literal" {
		t.Errorf("a user that is not a literal: %v", err)
	}
	if _, err := GenerateDefaults(fakeRepo(t, "robot$other")); err == nil || !strings.Contains(err.Error(), "program's default pull user") {
		t.Errorf("a pull user other than the program's: %v", err)
	}
	repo = fakeRepo(t, defaultPullUser)
	for _, f := range fakePackFiles {
		put(t, repo, f, "nothing here\n")
	}
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != packsDir+": no pack names the pull user of the origin registry" {
		t.Errorf("no pack naming the pull user: %v", err)
	}

	// The same holds for the account of the release registry: packs that
	// disagree, an account that is not a literal and no pack naming one.
	origin := "configs = { \"registry.example.test\" = { auth = { username = \"" + defaultPullUser + "\", password = var.harbor_robot_token } } }\n"
	repo = fakeRepo(t, defaultPullUser)
	put(t, repo, fakePackFiles[1], origin+strings.Replace(fakeReleaseLogin, `"example-bot"`, `"other-bot"`, 1))
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != fakePackFiles[1]+": the account of the release registry differs from the other packs" {
		t.Errorf("disagreeing release accounts: %v", err)
	}
	put(t, repo, fakePackFiles[1], origin+strings.Replace(fakeReleaseLogin, `"example-bot"`, `var.ghcr_user`, 1))
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != fakePackFiles[1]+": the account of the release registry is not a literal" {
		t.Errorf("a release account that is not a literal: %v", err)
	}
	for _, f := range fakePackFiles {
		put(t, repo, f, origin)
	}
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != packsDir+": no pack names the account of the release registry" {
		t.Errorf("no pack naming the release account: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(repo, packsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateDefaults(repo); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no packs' folder: %v", err)
	}
	repo = fakeRepo(t, defaultPullUser)
	put(t, repo, parentSource, "const legacyOriginRegistry = \"https://registry.example.test\"\n")
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != parentSource+": the default of parentAPIURL not found" {
		t.Errorf("no parentAPIURL: %v", err)
	}
	put(t, repo, parentSource, "func parentAPIURL() string {\n\treturn env(\"CATALYST_API_PUBLIC_URL\", \"https://console.example.test/sovereign\")\n}\n")
	if _, err := GenerateDefaults(repo); err == nil || err.Error() != parentSource+": legacyOriginRegistry not found" {
		t.Errorf("no legacyOriginRegistry: %v", err)
	}
}

func TestDefaultsWrittenAndChecked(t *testing.T) {
	repo := fakeRepo(t, defaultPullUser)
	out := filepath.Join(t.TempDir(), "etc", "node-content", "firstboot-defaults.json")
	var stderr bytes.Buffer
	if _, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--out=" + out}, &stderr); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("written file: %v %v", info, err)
	}
	if ev, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--check=" + out}, &stderr); err != nil || len(ev) != 1 {
		t.Errorf("check of the written file: %v %v", ev, err)
	}
	if err := os.WriteFile(out, []byte(`{"catalyst_api_url":"https://console.example.test/sovereign","ghcr_pull_user":"example-bot","registry_pull_user":"robot$tampered",`+
		strings.Replace(fakeVariables, `"charts/release"`, `"charts/other"`, 1)+`}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--check=" + out}, &stderr)
	if err == nil || err.Error() != out+" differs from the repository's defaults: registry_pull_user, variables.REGISTRY_PATH_RELEASE" {
		t.Errorf("tampered file: %v", err)
	}
	if err := os.WriteFile(out, []byte("{ \"catalyst_api_url\": \"https://console.example.test/sovereign\", \"ghcr_pull_user\": \"example-bot\", \"registry_pull_user\": \""+defaultPullUser+
		"\", "+fakeVariables+" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--check=" + out}, &stderr); err == nil || !strings.Contains(err.Error(), "in its bytes, not in its keys") {
		t.Errorf("same keys in other bytes: %v", err)
	}
	for _, args := range [][]string{{"defaults", "--out=" + out}, {"defaults", "--repo=" + repo}, {"defaults", "--repo=" + repo, "--out=" + out, "--check=" + out}} {
		if _, err := Main(context.Background(), args, &stderr); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

// TestDefaultsOfThisRepository generates the defaults file from this
// repository, the way the node content's build does, and holds each value to
// its source. The values are not written here: the sources hold them.
func TestDefaultsOfThisRepository(t *testing.T) {
	repo := filepath.Join("..", "..", "..", "..", "..")
	data, err := GenerateDefaults(repo)
	if err != nil {
		t.Fatal(err)
	}
	var d Values
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	if len(d) != 4 || len(d.Vars()) != 4 {
		t.Errorf("the file holds %d keys and %d variables, want the seven constants", len(d), len(d.Vars()))
	}
	// The three variables of the schema are the schema's defaults, which the
	// parent writes into every installation's variables today.
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(repo, schemaSource)))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]struct {
			Default string `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for _, k := range schemaVariables {
		if got := d.Vars()[k]; got == "" || got != schema.Properties[k].Default {
			t.Errorf("%s of the defaults file is not the schema's default", k)
		}
	}
	api, user, origin := d.Str("catalyst_api_url"), d.Str("registry_pull_user"), d.Vars()["ORIGIN_REGISTRY_HOST"]
	if !strings.HasPrefix(api, "https://") || origin == "" || strings.ContainsAny(origin, "/:") || user != defaultPullUser {
		t.Errorf("unexpected shapes: api https %v, origin %d bytes, pull user is the program's %v", strings.HasPrefix(api, "https://"), len(origin), user == defaultPullUser)
	}
	src, err := os.ReadFile(filepath.Clean(filepath.Join(repo, parentSource)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`env("CATALYST_API_PUBLIC_URL", "` + api + `")`, `const legacyOriginRegistry = "https://` + origin + `"`} {
		if !bytes.Contains(src, []byte(s)) {
			t.Errorf("%s does not define a value of the defaults file", parentSource)
		}
	}
	files, err := packFiles(os.DirFS(repo))
	if err != nil {
		t.Fatal(err)
	}
	release := d.Str("ghcr_pull_user")
	logins, accounts := 0, 0
	for _, f := range files {
		pack, err := os.ReadFile(filepath.Clean(filepath.Join(repo, f)))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pullUserPattern.FindAll(pack, -1) {
			logins++
			if !bytes.Contains(m, []byte(`username = "`+user+`"`)) {
				t.Errorf("%s does not name the pull user of the defaults file", f)
			}
		}
		for _, m := range releaseUserPattern.FindAllSubmatch(pack, -1) {
			if string(m[1]) == releaseUserReference {
				continue
			}
			accounts++
			if release == "" || string(m[1]) != `"`+release+`"` {
				t.Errorf("%s does not name the release registry's account of the defaults file", f)
			}
		}
	}
	if logins == 0 || accounts == 0 {
		t.Errorf("packs of this repository naming the pull user: %d, the release registry's account: %d", logins, accounts)
	}
	out := filepath.Join(t.TempDir(), "firstboot-defaults.json")
	var stderr bytes.Buffer
	if _, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--out=" + out}, &stderr); err != nil {
		t.Fatal(err)
	}
	if _, err := Main(context.Background(), []string{"defaults", "--repo=" + repo, "--check=" + out}, &stderr); err != nil {
		t.Fatal(err)
	}
}
