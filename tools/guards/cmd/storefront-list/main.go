// Command storefront-list writes the applications the storefront sells, from the Blueprints, and keeps the
// list of Blueprints sold before they are supported from growing.
//
// A Blueprint is sold when it is listed, of class application, data-service or ai-service, does not declare
// storefront.sold: false, and is supported or named in the baseline, docs/ledger/storefront-sold-before-supported.txt.
// The row a customer sees is the storefront block of its blueprint.yaml (spec.storefront of
// platform/_schemas/blueprint.schema.json): one key per line, indented four spaces, its value in JSON. The
// facts id, slug, class, visibility and lifecycle are read from the catalog the generator writes,
// products/catalyst/bootstrap/api/internal/catalog/blueprints.json. The command writes
// core/services/catalog/handlers/storefront.generated.json, which the catalog service embeds and seeds.
//
// The baseline has the form of docs/ledger/untested-modules.txt: one Blueprint slug per line, lines only removed.
// An entry leaves when its Blueprint becomes supported. The command fails when the baseline names a Blueprint
// that does not exist, one already supported, one twice, or one the storefront could never sell; and, with
// --base REF, when it names a Blueprint the baseline at REF does not (the --base HEAD^1 check of
// cmd/python-shrinks). When the baseline does not exist at REF there is nothing to compare and the check passes.
//
//	go run ./cmd/storefront-list                       write the list
//	go run ./cmd/storefront-list --check [--base REF]  write nothing; exit 1 when the list is stale or a rule is broken
//
// Exit 0 when every rule holds, 1 when one is broken (each problem is printed), 2 when an input cannot be read.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	catalogFile  = "products/catalyst/bootstrap/api/internal/catalog/blueprints.json"
	baselineFile = "docs/ledger/storefront-sold-before-supported.txt"
	outputFile   = "core/services/catalog/handlers/storefront.generated.json"
	command      = "go run ./cmd/storefront-list (in tools/guards)"
	writtenBy    = "go run ./cmd/storefront-list in tools/guards, from the storefront block of each blueprint.yaml; do not edit by hand"
)

var (
	sellable  = map[string]bool{"application": true, "data-service": true, "ai-service": true}
	productRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)
	keyLineRE = regexp.MustCompile(`^    ([A-Za-z]+): (.+)$`)
)

// blueprint holds the facts of one Blueprint of the catalog.
type blueprint struct {
	ID         string `json:"id"`
	Slug       string `json:"slug"`
	Visibility string `json:"visibility"`
	Class      string `json:"class"`
	Lifecycle  string `json:"lifecycle"`
}

// declared is spec.storefront of a blueprint.yaml.
type declared struct {
	Sold            *bool    `json:"sold"`
	Product         string   `json:"product"`
	Name            string   `json:"name"`
	Tagline         string   `json:"tagline"`
	Description     string   `json:"description"`
	Category        string   `json:"category"`
	Tags            []string `json:"tags"`
	Icon            string   `json:"icon"`
	IconBg          string   `json:"iconBg"`
	MinimumSize     string   `json:"minimumSize"`
	RecommendedSize string   `json:"recommendedSize"`
	Website         string   `json:"website"`
	License         string   `json:"license"`
	Featured        bool     `json:"featured"`
	Popular         bool     `json:"popular"`
	Free            bool     `json:"free"`
	Features        []string `json:"features"`
	RelatedApps     []string `json:"relatedApps"`
	Dependencies    []string `json:"dependencies"`
	RamMB           int      `json:"ramMB"`
	CPUMilli        int      `json:"cpuMilli"`
	DiskGB          int      `json:"diskGB"`
	HelmChart       string   `json:"helmChart"`
	HelmRepo        string   `json:"helmRepo"`
}

// app is a storefront row in the JSON of the catalog service's App (core/services/catalog/store).
type app struct {
	Slug            string   `json:"slug"`
	Name            string   `json:"name"`
	Tagline         string   `json:"tagline"`
	Description     string   `json:"description"`
	Category        string   `json:"category"`
	Tags            []string `json:"tags"`
	Icon            string   `json:"icon"`
	IconBg          string   `json:"icon_bg"`
	MinimumSize     string   `json:"minimum_size"`
	RecommendedSize string   `json:"recommended_size"`
	Website         string   `json:"website"`
	License         string   `json:"license"`
	Featured        bool     `json:"featured"`
	Popular         bool     `json:"popular"`
	Free            bool     `json:"free"`
	Features        []string `json:"features"`
	RelatedApps     []string `json:"related_apps"`
	Dependencies    []string `json:"dependencies,omitempty"`
	RamMB           int      `json:"ram_mb"`
	CPUMilli        int      `json:"cpu_milli"`
	DiskGB          int      `json:"disk_gb"`
	HelmChart       string   `json:"helm_chart"`
	HelmRepo        string   `json:"helm_repo"`
}

type row struct {
	Blueprint string `json:"blueprint"`
	App       app    `json:"app"`
}

type list struct {
	WrittenBy string `json:"writtenBy"`
	Rows      []row  `json:"rows"`
}

// block is the storefront block of one blueprint.yaml.
type block struct {
	file string
	keys int
	decl declared
}

func run(args []string, root string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("storefront-list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := fs.Bool("check", false, "write nothing; exit 1 when the committed list is stale or a rule is broken")
	base := fs.String("base", "", "a Git revision: exit 1 when the baseline names a Blueprint the baseline at it does not")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	catalog, err := readCatalog(root)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	blocks, err := readBlocks(root)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	baseline, err := readBaseline(filepath.Join(root, baselineFile))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	rows, problems := sold(catalog, blocks, baseline)
	if *base != "" {
		grown, note, err := grownSince(root, *base, baseline)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		if note != "" {
			_, _ = fmt.Fprintln(stdout, note)
		}
		problems = append(problems, grown...)
	}
	if len(problems) > 0 {
		for _, p := range problems {
			_, _ = fmt.Fprintln(stderr, p)
		}
		return 1
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(list{WrittenBy: writtenBy, Rows: rows}); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	target := filepath.Join(root, outputFile)
	if *check {
		have, err := os.ReadFile(target) // #nosec G304 -- a path inside the repository
		if err != nil || !bytes.Equal(have, buf.Bytes()) {
			_, _ = fmt.Fprintf(stderr, "%s is stale; run %s and commit the result\n", outputFile, command)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "%s is in sync: %d rows\n", outputFile, len(rows))
		return 0
	}
	// Git records no permission but the executable bit, so the owner-only mode
	// changes nothing in the commit.
	if err := os.WriteFile(target, buf.Bytes(), 0o600); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	_, _ = fmt.Fprintf(stdout, "wrote %s: %d rows\n", outputFile, len(rows))
	return 0
}

// sold returns the rows of the Blueprints the storefront sells, sorted by product, and every broken rule.
func sold(catalog []blueprint, blocks map[string]block, baseline []string) ([]row, []string) {
	var problems []string
	byID := map[string]blueprint{}
	bySlug := map[string]blueprint{}
	for _, b := range catalog {
		byID[b.ID] = b
		bySlug[b.Slug] = b
	}
	ids := make([]string, 0, len(blocks))
	for id := range blocks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		blk := blocks[id]
		if _, ok := byID[id]; !ok {
			problems = append(problems, fmt.Sprintf("%s declares spec.storefront, but %s holds no Blueprint %s", blk.file, catalogFile, id))
		}
		if notSold(blk) {
			if blk.keys != 1 {
				problems = append(problems, fmt.Sprintf("%s: spec.storefront says sold: false and so holds no other key", blk.file))
			}
			continue
		}
		if !productRE.MatchString(blk.decl.Product) {
			problems = append(problems, fmt.Sprintf("%s: spec.storefront.product %q is not a lower-case slug", blk.file, blk.decl.Product))
		}
		if blk.decl.Name == "" {
			problems = append(problems, fmt.Sprintf("%s: spec.storefront holds no name, the name a customer sees", blk.file))
		}
	}
	inBase := map[string]bool{}
	for _, slug := range baseline {
		b, ok := bySlug[slug]
		blk, has := blocks[b.ID]
		switch {
		case inBase[slug]:
			problems = append(problems, fmt.Sprintf("%s names %s twice", baselineFile, slug))
		case !ok:
			problems = append(problems, fmt.Sprintf("%s names %s, which is no Blueprint of %s", baselineFile, slug, catalogFile))
		case b.Lifecycle == "supported":
			problems = append(problems, fmt.Sprintf("%s names %s, which is supported and so sold without it: remove the line", baselineFile, slug))
		case b.Visibility != "listed" || !sellable[b.Class] || (has && notSold(blk)):
			problems = append(problems, fmt.Sprintf("%s names %s, which the storefront never sells (visibility %s, class %s, or storefront.sold: false)", baselineFile, slug, b.Visibility, b.Class))
		}
		inBase[slug] = true
	}
	rows := []row{}
	products := map[string]string{}
	for _, b := range catalog {
		blk, has := blocks[b.ID]
		if b.Visibility != "listed" || !sellable[b.Class] || (has && notSold(blk)) {
			continue
		}
		if b.Lifecycle != "supported" && !inBase[b.Slug] {
			continue
		}
		if !has {
			problems = append(problems, fmt.Sprintf("%s is sold, but its blueprint.yaml declares no spec.storefront", b.ID))
			continue
		}
		d := blk.decl
		if other, dup := products[d.Product]; dup {
			problems = append(problems, fmt.Sprintf("%s and %s both sell the product %s", other, b.ID, d.Product))
			continue
		}
		products[d.Product] = b.ID
		rows = append(rows, row{Blueprint: b.ID, App: app{
			Slug: d.Product, Name: d.Name, Tagline: d.Tagline, Description: d.Description, Category: d.Category,
			Tags: d.Tags, Icon: d.Icon, IconBg: d.IconBg, MinimumSize: d.MinimumSize, RecommendedSize: d.RecommendedSize,
			Website: d.Website, License: d.License, Featured: d.Featured, Popular: d.Popular, Free: d.Free,
			Features: d.Features, RelatedApps: d.RelatedApps, Dependencies: d.Dependencies,
			RamMB: d.RamMB, CPUMilli: d.CPUMilli, DiskGB: d.DiskGB, HelmChart: d.HelmChart, HelmRepo: d.HelmRepo,
		}})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].App.Slug < rows[j].App.Slug })
	return rows, problems
}

func notSold(blk block) bool { return blk.decl.Sold != nil && !*blk.decl.Sold }

func readCatalog(root string) ([]blueprint, error) {
	raw, err := os.ReadFile(filepath.Join(root, catalogFile)) // #nosec G304 -- a path inside the repository
	if err != nil {
		return nil, err
	}
	var doc struct {
		Blueprints []blueprint `json:"blueprints"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %v", catalogFile, err)
	}
	if len(doc.Blueprints) == 0 {
		return nil, fmt.Errorf("%s holds no Blueprint", catalogFile)
	}
	return doc.Blueprints, nil
}

// readBlocks reads the storefront block of every blueprint.yaml, keyed by its metadata.name.
func readBlocks(root string) (map[string]block, error) {
	var files []string
	for _, dir := range []string{"platform", "products"} {
		found, err := filepath.Glob(filepath.Join(root, dir, "*", "blueprint.yaml"))
		if err != nil {
			return nil, err
		}
		files = append(files, found...)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no platform/*/blueprint.yaml or products/*/blueprint.yaml under %s", root)
	}
	sort.Strings(files)
	blocks := map[string]block{}
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			return nil, err
		}
		text, err := os.ReadFile(f) // #nosec G304 -- a blueprint.yaml of the repository
		if err != nil {
			return nil, err
		}
		name, blk, err := parse(string(text))
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rel, err)
		}
		if blk == nil {
			continue
		}
		if name == "" {
			return nil, fmt.Errorf("%s declares spec.storefront but no metadata.name", rel)
		}
		blk.file = rel
		blocks[name] = *blk
	}
	return blocks, nil
}

// parse returns metadata.name and the storefront block of a blueprint.yaml, nil when it declares none.
func parse(text string) (string, *block, error) {
	name, top := "", ""
	var members []string
	seen := map[string]bool{}
	in, count := false, 0
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		if indent == 0 {
			top, in = strings.SplitN(line, ":", 2)[0], false
			continue
		}
		if indent == 2 {
			in = false
			if top == "metadata" && name == "" && strings.HasPrefix(line, "  name:") {
				name = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "  name:")), `"'`)
			}
			if top == "spec" && strings.HasPrefix(line, "  storefront:") {
				if strings.TrimSpace(strings.TrimPrefix(line, "  storefront:")) != "" {
					return "", nil, fmt.Errorf("line %d: write spec.storefront one key per line", i+1)
				}
				in, count = true, count+1
			}
			continue
		}
		if !in {
			continue
		}
		m := keyLineRE.FindStringSubmatch(line)
		if m == nil || !json.Valid([]byte(m[2])) {
			return "", nil, fmt.Errorf("line %d: spec.storefront holds %q; write one key per line, indented four spaces, its value in JSON", i+1, trimmed)
		}
		if seen[m[1]] {
			return "", nil, fmt.Errorf("line %d: spec.storefront holds %s twice", i+1, m[1])
		}
		seen[m[1]] = true
		members = append(members, strconv.Quote(m[1])+": "+m[2])
	}
	switch count {
	case 0:
		return name, nil, nil
	case 1:
	default:
		return "", nil, fmt.Errorf("spec.storefront is declared %d times", count)
	}
	dec := json.NewDecoder(strings.NewReader("{" + strings.Join(members, ", ") + "}"))
	dec.DisallowUnknownFields()
	blk := &block{keys: len(members)}
	if err := dec.Decode(&blk.decl); err != nil {
		return "", nil, fmt.Errorf("spec.storefront: %v", err)
	}
	return name, blk, nil
}

func readBaseline(path string) ([]string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a path inside the repository
	if err != nil {
		return nil, err
	}
	return entries(string(raw)), nil
}

// entries returns the lines of a baseline that are neither blank nor a comment.
func entries(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// grownSince returns a problem for each entry of the baseline that the baseline at base does not hold.
func grownSince(root, base string, now []string) ([]string, string, error) {
	if _, err := gitOut(root, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		return nil, "", err
	}
	if _, err := gitOut(root, "cat-file", "-e", base+":"+baselineFile); err != nil {
		return nil, fmt.Sprintf("%s does not exist at %s: the growth check has nothing to compare", baselineFile, base), nil
	}
	text, err := gitOut(root, "show", base+":"+baselineFile)
	if err != nil {
		return nil, "", err
	}
	before := map[string]bool{}
	for _, e := range entries(text) {
		before[e] = true
	}
	var problems []string
	for _, e := range now {
		if !before[e] {
			problems = append(problems, fmt.Sprintf("%s names %s, which it does not name at %s: the list only shrinks; sell %s once it is supported", baselineFile, e, base, e))
		}
	}
	return problems, "", nil
}

func gitOut(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s in %q: %v %s", strings.Join(args, " "), root, err, strings.TrimSpace(stderr.String()))
	}
	return string(b), nil
}

func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func main() { os.Exit(run(os.Args[1:], repoRoot(), os.Stdout, os.Stderr)) }
