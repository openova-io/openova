package firstboot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// defaultsFile is the file of the parent's constants the node content
// carries: the parent's API address, the origin registry's host, the pull
// user's name, the account name of the release registry's login, the GitOps
// repository's address and the release source's paths. Every installation of one parent has the same values, so they come
// from the image; user data names one only to override it. The file has the
// format of the values file and holds nothing secret. A node without the file
// reads its values exactly as before.
const defaultsFile = "/etc/node-content/firstboot-defaults.json"

// schemaVariables are the variables whose default the defaults file carries
// from the variables schema: the GitOps repository's address and the release
// source (the charts' project and the release's repository).
var schemaVariables = []string{"GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"}

// defaultKeys are the keys the defaults file holds, the only ones it may
// hold. A name "variables.<KEY>" is a key of the variables object.
var defaultKeys = []string{"catalyst_api_url", "registry_pull_user", "ghcr_pull_user", "variables.ORIGIN_REGISTRY_HOST",
	"variables.GITOPS_REPO_URL", "variables.REGISTRY_PATH_CHARTS", "variables.REGISTRY_PATH_RELEASE"}

// loadDefaults reads the defaults file of the image under root. No file is
// no defaults; a key outside defaultKeys is refused by name.
func loadDefaults(root string) (Values, error) {
	p := filepath.Join(root, defaultsFile)
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	d, err := LoadValues(p)
	if err != nil {
		return nil, fmt.Errorf("defaults of the image: %w", err)
	}
	var extra []string
	for k, x := range d {
		if k == "variables" {
			m, ok := x.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("defaults of the image: variables is not an object")
			}
			for inner := range m {
				if !slices.Contains(defaultKeys, "variables."+inner) {
					extra = append(extra, "variables."+inner)
				}
			}
			continue
		}
		if !slices.Contains(defaultKeys, k) {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		slices.Sort(extra)
		return nil, fmt.Errorf("defaults of the image: keys that are not a constant of the parent: %s", strings.Join(extra, ", "))
	}
	return d, nil
}

// withDefaults fills each key of defaultKeys that v lacks from d. A key
// present in v, even empty, is v's. It returns where each key came from, in
// the order of defaultKeys: "the image", "user data" or "neither".
func withDefaults(v, d Values) []string {
	var source []string
	for _, k := range defaultKeys {
		in, dm := v, map[string]any(d)
		inner, isVar := strings.CutPrefix(k, "variables.")
		if isVar {
			dm, _ = d["variables"].(map[string]any)
			if _, present := v["variables"]; !present && dm != nil {
				if _, has := dm[inner]; has {
					v["variables"] = map[string]any{}
				}
			}
			m, _ := v["variables"].(map[string]any)
			in = m
		} else {
			inner = k
		}
		x, has := dm[inner]
		_, set := in[inner]
		switch {
		case set:
			source = append(source, k+" from user data")
		case has && in != nil:
			in[inner] = x
			source = append(source, k+" from the image")
		default:
			source = append(source, k+" from neither")
		}
	}
	return source
}

// loadWithDefaults reads the values file at path and fills the parent's
// constants it lacks from the image's defaults under root. The second result
// names the source of each constant, or is nil when the image carries no
// defaults file (the values are then exactly the file's).
func loadWithDefaults(root, path string) (Values, []string, error) {
	v, err := LoadValues(path)
	if err != nil {
		return nil, nil, err
	}
	d, err := loadDefaults(root)
	if err != nil || d == nil {
		return v, nil, err
	}
	return v, withDefaults(v, d), nil
}

// The sources of the defaults file, relative to the repository's root: where
// the parent's constants are defined today for the first boot.
const (
	// parentSource holds the parent's API address (parentAPIURL) and the
	// origin registry's address (legacyOriginRegistry), which the parent
	// writes into every new installation's inputs.
	parentSource = "products/catalyst/bootstrap/api/internal/provisioner/provisioner.go"
	// packsDir holds one folder per pack; a folder whose name starts with "_"
	// holds the packs' shared files and is not a pack. The pull user is read
	// from the packs found by listing this folder, never from a list of names:
	// every Terraform file of a pack that writes the node registry login to
	// the origin registry names the pull user, and they must agree.
	packsDir = "infra/providers"
	// schemaSource is the variables schema: the parent fills every variable
	// it does not set from the schema's default, schemaVariables among them.
	schemaSource = "core/controllers/pkg/upstream/contract/c5-upstream-variables.schema.json"
)

var (
	parentAPIPattern = regexp.MustCompile(`func parentAPIURL\(\) string \{\s*return env\("CATALYST_API_PUBLIC_URL", "([^"]+)"\)`)
	originPattern    = regexp.MustCompile(`(?m)^const legacyOriginRegistry = "https?://([^"/]+)"$`)
	// pullUserPattern finds the node registry login to the origin registry;
	// its user must be a literal (literalPattern).
	pullUserPattern = regexp.MustCompile(`username = ([^,\n]*), password = var\.harbor_robot_token`)
	literalPattern  = regexp.MustCompile(`^"([^"]+)"$`)
	// releaseUserPattern finds a pack's definition of the account name of the
	// release registry's login; a line that refers to the definition
	// (releaseUserReference) is not one, any other value must be a literal.
	releaseUserPattern   = regexp.MustCompile(`(?m)^[ \t]*ghcr_pull_username[ \t]*=[ \t]*([^\n]*?)[ \t]*$`)
	releaseUserReference = "local.ghcr_pull_username"
)

// packLogin names the login a pack defines and how its errors name it.
type packLogin struct {
	pattern *regexp.Regexp
	skip    string // a value that refers to the definition, not one
	long    string // "the pull user of the origin registry"
	short   string // "the pull user"
}

var (
	originLogin  = packLogin{pattern: pullUserPattern, long: "the pull user of the origin registry", short: "the pull user"}
	releaseLogin = packLogin{pattern: releaseUserPattern, skip: releaseUserReference,
		long: "the account of the release registry", short: "the account of the release registry"}
)

// packFiles returns every Terraform file of every pack under packsDir,
// relative to repo and in lexical order. A folder whose name starts with "."
// inside a pack (a local tool cache) is not read.
func packFiles(repo fs.FS) ([]string, error) {
	packs, err := fs.ReadDir(repo, packsDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, p := range packs {
		if !p.IsDir() || strings.HasPrefix(p.Name(), "_") {
			continue
		}
		err := fs.WalkDir(repo, packsDir+"/"+p.Name(), func(name string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && strings.HasPrefix(d.Name(), "."):
				return fs.SkipDir
			case !d.IsDir() && strings.HasSuffix(name, ".tf"):
				files = append(files, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// packsUser reads the user of login l from the packs of repo: every
// definition found must name the same literal user, and at least one pack
// must name it.
func packsUser(repo fs.FS, l packLogin) (string, error) {
	files, err := packFiles(repo)
	if err != nil {
		return "", err
	}
	user := ""
	for _, f := range files {
		data, err := fs.ReadFile(repo, f)
		if err != nil {
			return "", err
		}
		for _, m := range l.pattern.FindAllSubmatch(data, -1) {
			if l.skip != "" && string(m[1]) == l.skip {
				continue
			}
			lit := literalPattern.FindSubmatch(m[1])
			if lit == nil {
				return "", fmt.Errorf("%s: %s is not a literal", f, l.long)
			}
			if user == "" {
				user = string(lit[1])
			}
			if string(lit[1]) != user {
				return "", fmt.Errorf("%s: %s differs from the other packs", f, l.short)
			}
		}
	}
	if user == "" {
		return "", fmt.Errorf("%s: no pack names %s", packsDir, l.long)
	}
	return user, nil
}

// GenerateDefaults writes the defaults file from the repository at repo: the
// values the parent writes today, each read from its source. A source that no
// longer has its pattern, or packs that disagree, stop the generation.
func GenerateDefaults(repo string) ([]byte, error) {
	src, err := os.ReadFile(filepath.Join(repo, parentSource)) // #nosec G304 -- a source file of the repository the build names
	if err != nil {
		return nil, err
	}
	api := parentAPIPattern.FindSubmatch(src)
	if api == nil {
		return nil, fmt.Errorf("%s: the default of parentAPIURL not found", parentSource)
	}
	origin := originPattern.FindSubmatch(src)
	if origin == nil {
		return nil, fmt.Errorf("%s: legacyOriginRegistry not found", parentSource)
	}
	user, err := packsUser(os.DirFS(repo), originLogin)
	if err != nil {
		return nil, err
	}
	if user != defaultPullUser {
		return nil, errors.New("the packs' pull user differs from the program's default pull user")
	}
	releaseUser, err := packsUser(os.DirFS(repo), releaseLogin)
	if err != nil {
		return nil, err
	}
	vars, err := schemaDefaults(repo)
	if err != nil {
		return nil, err
	}
	vars["ORIGIN_REGISTRY_HOST"] = string(origin[1])
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	err = enc.Encode(map[string]any{
		"catalyst_api_url":   string(api[1]),
		"ghcr_pull_user":     releaseUser,
		"registry_pull_user": user,
		"variables":          vars,
	})
	return out.Bytes(), err
}

// schemaDefaults reads the default of each of schemaVariables from the
// variables schema of the repository at repo. A variable without a default
// (or with one that is not a string) stops the generation, naming it.
func schemaDefaults(repo string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(repo, schemaSource)) // #nosec G304 -- a source file of the repository the build names
	if err != nil {
		return nil, err
	}
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("%s: %w", schemaSource, err)
	}
	vars := map[string]string{}
	for _, k := range schemaVariables {
		d, ok := schema.Properties[k]["default"].(string)
		if !ok {
			return nil, fmt.Errorf("%s: %s has no default", schemaSource, k)
		}
		vars[k] = d
	}
	return vars, nil
}

// defaultsAction writes the defaults file (out) or checks one (check) against
// the repository at repo. A check names the keys that differ, never a value.
func defaultsAction(repo, out, check string) ([]string, error) {
	want, err := GenerateDefaults(repo)
	if err != nil {
		return nil, err
	}
	if out != "" {
		if err := writeFile(out, want, 0o644); err != nil {
			return nil, err
		}
		return []string{"defaults written to " + out}, nil
	}
	got, err := os.ReadFile(filepath.Clean(check)) // #nosec G304 -- the defaults file the check names
	if err != nil {
		return nil, err
	}
	if bytes.Equal(got, want) {
		return []string{check + " equals the repository's defaults"}, nil
	}
	var w, g Values
	_ = json.Unmarshal(want, &w)
	if err := json.Unmarshal(got, &g); err != nil {
		return nil, fmt.Errorf("%s: not a JSON object: %w", check, err)
	}
	var differ []string
	for _, k := range defaultKeys {
		if lookup(g, k) != lookup(w, k) {
			differ = append(differ, k)
		}
	}
	if len(differ) == 0 {
		return nil, fmt.Errorf("%s differs from the repository's defaults in its bytes, not in its keys", check)
	}
	return nil, fmt.Errorf("%s differs from the repository's defaults: %s", check, strings.Join(differ, ", "))
}

// lookup returns a key of defaultKeys from v as "=" and its text, or "" when
// v does not set it, so a key set empty differs from a key not set.
func lookup(v Values, k string) string {
	if inner, ok := strings.CutPrefix(k, "variables."); ok {
		m, _ := v["variables"].(map[string]any)
		if x, has := m[inner]; has {
			return "=" + text(x)
		}
		return ""
	}
	if x, has := v[k]; has {
		return "=" + text(x)
	}
	return ""
}
