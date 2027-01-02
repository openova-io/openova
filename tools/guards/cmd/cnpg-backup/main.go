// Command cnpg-backup holds that every CloudNativePG Cluster a chart of this
// repository renders can be backed up, and that the kit turns it on (decision
// record 0036, B1 database row, B7):
//
//  1. a template with a Cluster holds the backup section (barmanObjectStore with
//     a destinationPath), written there or in a define it includes;
//
//  2. the same Cluster has a ScheduledBackup: in a define the template includes,
//     or in a template of the same folder. The archive alone restores nothing;
//
//  3. a kit release of such a chart gives it the bucket and the endpoint of the
//     Sovereign's object store (valuesFrom, targetPath ending in
//     objectStore.bucket and objectStore.endpoint), none of them optional, and a
//     backup.region. A chart leaves the section out without a bucket, so a
//     release that lacks these installs a database without a backup, silently;
//
//  4. a chart with a Cluster that no kit release installs is backed up with every
//     Application of it: its Blueprint orders a bucket for its own database
//     (spec.requires, object-storage with backupOf), and the Cluster takes the
//     archive from .Values.backup, where that binding sets it (decision record
//     0083). One that cannot stands in noKit, with the reason;
//
//  5. the archive belongs to one life of the database, not to its name: the
//     section's serverName comes from a define that reads the live Cluster
//     (lookup). The operator refuses a non-empty archive for a new data
//     directory, so a Cluster made again under a fixed serverName, or under none
//     (then it is the Cluster's name), never archives and fills its volume;
//
//  6. the names of all lives are recorded in a ConfigMap that outlives the
//     release (label backup-archives, resource policy keep), found like the
//     ScheduledBackup. Without it nobody knows which archive to restore.
//
//  7. a Cluster with a backup section sets AWS_REQUEST_CHECKSUM_CALCULATION and
//     AWS_RESPONSE_CHECKSUM_VALIDATION to when_required in its env: newer S3
//     clients in the operand image send a request checksum by default, and some
//     S3-compatible stores refuse the upload. A Cluster that cannot archive keeps
//     its log files, and a former primary among its instances never gets ready;
//
//  8. no image of a Cluster stands on a floating tag (none but a major version, a
//     flavour of one, or a word like latest): the tag moves, and with it the
//     tools that write the archive. A tag with a minor version, or a digest, is
//     pinned;
//
//  9. a Cluster with a backup section mounts a key of the store's login Secret by
//     spec.projectedVolumeTemplate, not optional, so that no instance starts
//     before the login is there: an instance that does not find it at its start
//     never archives. The test pair of fixedName is left out;
//
//  10. a release with a Cluster that a controller makes at run time (atRunTime)
//     gives it bucket, endpoint and region too. Every Go source that writes a
//     HelmRelease or a Cluster is found by that trait and stands in atRunTime or,
//     with the reason, in otherObjects.
//
// With -render <dir> it judges the Clusters of the kit's render instead (see
// render.go).
//
// An entry of exempt or noKit that nothing needs is a finding too.
//
// It reads the text of platform/, products/ and core/ */templates/ and
// clusters/_template/bootstrap-kit/; for rule 8 every YAML, helper and OpenTofu
// file of platform/, products/, core/, clusters/ and infra/ outside the tests.
// Not seen: a Cluster inside a packed dependency (charts/*.tgz), one whose
// apiVersion or kind is computed, and whether an Organization's own install got
// the binding its Blueprint orders (tests of the API and of the controllers).
// Run from tools/guards: go run ./cmd/cnpg-backup [-root <tree>] [-render <dir>]. Exit 0 every
// Cluster is covered, 1 a finding, 2 nothing was judged.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// exempt names a template in which ONE Cluster may stand without a backup
// section, with the reason. A second one in the same file is a finding.
var exempt = map[string]string{
	"products/catalyst/chart/templates/qa-fixtures/cnpg-clusters-qa.yaml": "the replica half of the test pair: test data, rendered only with qaFixtures.enabled; the primary half beside it is backed up",
}

// noInstance names a kit release of such a chart that installs no Cluster, with
// the reason. The release must switch its Cluster off itself, not by a variable:
// `enabled: false`, or `clusterSubstrate: false` in the chart bp-kagent.
var noInstance = map[string]string{
	"bp-kagent-atelet":          "installs the node agent only; the release bp-kagent holds the database",
	"bp-kagent-crds":            "installs the resource definitions only; the release bp-kagent holds the database",
	"bp-postgres-shared-retire": "runs the retire gate of the owner logins only",
}

// noKit names a chart with a Cluster whose backup neither a kit release nor its
// Blueprint turns on, with the reason. It is empty: every database has one.
var noKit = map[string]string{}

// fixedName names a template whose Cluster may keep a fixed archive name, with
// the reason (rules 5, 6 and 9).
var fixedName = map[string]string{
	"products/catalyst/chart/templates/qa-fixtures/cnpg-clusters-qa.yaml": "test data of a test pair, rendered only with qaFixtures.enabled: nobody restores an earlier life of it",
}

const kitDir = "clusters/_template/bootstrap-kit"

var (
	comment   = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	lineNote  = regexp.MustCompile(`(?m)^\s*#.*$`)
	separator = regexp.MustCompile(`(?m)^---\s*$`)
	define    = regexp.MustCompile(`\{\{-?\s*define\s+"([^"]+)"\s*-?\}\}`)
	include   = regexp.MustCompile(`\b(?:include|template)\s+"([^"]+)"`)
	apiLine   = regexp.MustCompile(`(?m)^( *)apiVersion:\s*["']?postgresql\.cnpg\.io/`)
	section   = regexp.MustCompile(`(?m)^\s*barmanObjectStore:\s*$`)
	target    = regexp.MustCompile(`(?m)^\s*destinationPath:\s*\S`)
	archive   = regexp.MustCompile(`(?m)^\s*serverName:\s*\{\{-?\s*include\s+"([^"]+)"`)
	readsLive = regexp.MustCompile(`\blookup\s+"postgresql\.cnpg\.io/v1"\s+"Cluster"`)
	records   = regexp.MustCompile(`(?m)^\s*catalyst\.openova\.io/role:\s*backup-archives\s*$`)
	keeps     = regexp.MustCompile(`(?m)^\s*helm\.sh/resource-policy:\s*keep\s*$`)
	chartName = regexp.MustCompile(`(?m)^name:\s*["']?([A-Za-z0-9-]+)`)
	kitChart  = regexp.MustCompile(`(?m)^      chart:\s*["']?([A-Za-z0-9-]+)["']?\s*$`)
	// The name of the release and its literal switch at the top level of values.
	releaseName = regexp.MustCompile(`(?m)^metadata:\n  name:\s*([a-z0-9-]+)`)
	switchedOff = regexp.MustCompile(`(?m)^    (?:enabled|clusterSubstrate):\s*false\s*$`)
	// The volume that waits for the login of the store (rule 9), and what undoes it.
	waits     = regexp.MustCompile(`(?m)^\s*projectedVolumeTemplate:\s*\n\s*sources:\s*\n\s*- secret:\s*\n\s*name:\s*\S.*\n\s*items:\s*\n\s*- key:\s*\S`)
	optional  = regexp.MustCompile(`(?m)^\s*optional:\s*true\s*$`)
	backupKey = regexp.MustCompile(`(?m)^( *)backup:\s*$`)
)

// checksumEnv are the variables of rule 7, each with the entry that sets it.
var checksumEnv = map[string]*regexp.Regexp{
	"AWS_REQUEST_CHECKSUM_CALCULATION": envEntry("AWS_REQUEST_CHECKSUM_CALCULATION"),
	"AWS_RESPONSE_CHECKSUM_VALIDATION": envEntry("AWS_RESPONSE_CHECKSUM_VALIDATION"),
}

func envEntry(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*- name:\s*["']?` + name + `["']?\s*\n\s*value:\s*["']?when_required["']?\s*$`)
}

const waitHint = "an instance that starts before the login Secret is there never archives; mount one key of it by projectedVolumeTemplate, as the chart's cnpgBackupSpec does"

// The places a tag of the operand image is written in (rule 8).
var (
	pinnedTag  = regexp.MustCompile(`^[0-9]+\.[0-9]`)
	imageTag   = regexp.MustCompile(`cloudnative-pg/postgresql:([A-Za-z0-9_][A-Za-z0-9._-]*)(@sha256:[0-9a-f]{64})?`)
	versionTag = regexp.MustCompile(`\bpgVersion["']?\s*:[ \t]*["']?([A-Za-z0-9_][A-Za-z0-9._-]*)(@sha256:[0-9a-f]{64})?`)
	defaultTag = regexp.MustCompile(`\bpgVersion\s*\|\s*default\s+["']?([A-Za-z0-9_][A-Za-z0-9._-]*)(@sha256:[0-9a-f]{64})?`)
	schemaTag  = regexp.MustCompile(`(?m)^ *(?:- )?pgVersion:[ \t]*\n(?:[ \t]*\n| *(?:type|title|description|examples|enum|pattern):.*\n| *- .*\n)*? *default:[ \t]*["']?([A-Za-z0-9_][A-Za-z0-9._-]*)(@sha256:[0-9a-f]{64})?`)
	splitTag   = regexp.MustCompile(`(?m)^ *repository:[ \t]*["']?[^\s"']*cloudnative-pg/postgresql["']?[ \t]*\n(?:[ \t]*\n)* *tag:[ \t]*["']?([A-Za-z0-9_][A-Za-z0-9._-]*)(@sha256:[0-9a-f]{64})?`)
)

// floatingTags returns the floating tags of the operand image in one text.
func floatingTags(text string) (tags []string) {
	for _, re := range []*regexp.Regexp{imageTag, versionTag, defaultTag, schemaTag, splitTag} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if m[2] == "" && !pinnedTag.MatchString(m[1]) {
				tags = append(tags, m[1])
			}
		}
	}
	return tags
}

// judgeImages returns the findings of rule 8.
func judgeImages(root string) (findings []string, err error) {
	for _, top := range []string{"platform", "products", "core", "clusters", "infra"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p == filepath.Join(root, top) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "node_modules", "tests", "testdata", ".terraform":
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(p) {
			case ".yaml", ".yml", ".tpl", ".tf", ".tftpl":
			default:
				return nil
			}
			b, err := os.ReadFile(p) // #nosec G304 -- a file of the tree
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			for _, tag := range floatingTags(strip(string(b))) {
				findings = append(findings, rel+": the database image stands on the floating tag "+tag+": name a minor version (16.15-<build>) or a digest; a tag that moves changes the archive's tools without a change here")
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return findings, nil
}

// isKind says that one document is a CloudNativePG object of the kind.
func isKind(doc, kind string) bool {
	m := apiLine.FindStringSubmatch(doc)
	return m != nil && regexp.MustCompile(`(?m)^`+m[1]+`kind:\s*["']?`+kind+`["']?\s*$`).MatchString(doc)
}

func strip(text string) string {
	return lineNote.ReplaceAllString(comment.ReplaceAllString(text, ""), "")
}

// template is one template file without its comments and its defines.
type template struct{ path, body string }

type chart struct {
	name, dir string
	files     []template
	defines   map[string]string
}

// reach is the text plus every define of the chart it includes, transitively.
func (c chart) reach(text string) string {
	seen, all := map[string]bool{}, text
	for queue := []string{text}; len(queue) > 0; queue = queue[1:] {
		for _, m := range include.FindAllStringSubmatch(queue[0], -1) {
			if body, ok := c.defines[m[1]]; ok && !seen[m[1]] {
				seen[m[1]] = true
				all += "\n---\n" + body
				queue = append(queue, body)
			}
		}
	}
	return all
}

func hasKind(text, kind string) bool {
	for _, doc := range separator.Split(text, -1) {
		if isKind(doc, kind) {
			return true
		}
	}
	return false
}

// hasRecord says that the text holds the kept record of the archives' names.
func hasRecord(text string) bool {
	for _, doc := range separator.Split(text, -1) {
		if records.MatchString(doc) && keeps.MatchString(doc) {
			return true
		}
	}
	return false
}

// ownsArchive says that every backup section of the text names its archive by a
// define that reads the live Cluster.
func (c chart) ownsArchive(text string) bool {
	names := archive.FindAllStringSubmatch(text, -1)
	for _, m := range names {
		if !readsLive.MatchString(c.defines[m[1]]) {
			return false
		}
	}
	return len(names) >= len(section.FindAllString(text, -1))
}

// splitDefines takes the defines out of a file. A define ends where the next one
// begins or the file ends: a helper file holds nothing but defines, and a
// template that mixes both keeps its defines first or last.
func splitDefines(text string, into map[string]string) string {
	at := define.FindAllStringSubmatchIndex(text, -1)
	if len(at) == 0 {
		return text
	}
	for i, m := range at {
		end := len(text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		into[text[m[2]:m[3]]] = text[m[1]:end]
	}
	return text[:at[0][0]]
}

func readCharts(root string) ([]chart, error) {
	var charts []chart
	for _, top := range []string{"platform", "products", "core"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p == filepath.Join(root, top) {
					return nil
				}
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if d.IsDir() || d.Name() != "Chart.yaml" {
				return nil
			}
			c, err := readChart(root, filepath.Dir(p))
			if err != nil {
				return err
			}
			charts = append(charts, c)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return charts, nil
}

func readChart(root, dir string) (chart, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) // #nosec G304 -- a file of the tree
	if err != nil {
		return chart{}, err
	}
	m := chartName.FindSubmatch(raw)
	if m == nil {
		return chart{}, fmt.Errorf("%s/Chart.yaml has no name", dir)
	}
	c := chart{name: string(m[1]), dir: dir, defines: map[string]string{}}
	err = filepath.WalkDir(filepath.Join(dir, "templates"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		ext := filepath.Ext(p)
		if d.IsDir() || (ext != ".yaml" && ext != ".yml" && ext != ".tpl") {
			return nil
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the tree
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		text := strip(string(b))
		if ext == ".tpl" {
			splitDefines(text, c.defines)
			return nil
		}
		// A .yaml may hold a define before or after its object: the define text is
		// read for the includes, the whole file is judged for the object.
		splitDefines(text, c.defines)
		c.files = append(c.files, template{path: rel, body: text})
		return nil
	})
	return c, err
}

// judgeCharts returns the findings of rules 1, 2, 5, 6, 7 and 9, the charts with a Cluster,
// the number of Clusters and the exempt entries that were used.
func judgeCharts(charts []chart, exempt map[string]string) (findings []string, with map[string]bool, clusters int, used map[string]bool) {
	with, used = map[string]bool{}, map[string]bool{}
	for _, c := range charts {
		for _, f := range c.files {
			for _, doc := range separator.Split(f.body, -1) {
				if !isKind(doc, "Cluster") {
					continue
				}
				clusters++
				with[c.name] = true
				text := c.reach(doc)
				if !section.MatchString(text) || !target.MatchString(text) {
					if exempt[f.path] != "" && !used[f.path] {
						used[f.path] = true
						continue
					}
					findings = append(findings, f.path+": a CloudNativePG Cluster without a backup section: include the chart's cnpgBackupSpec in its spec (barmanObjectStore with a destinationPath of its own), or name the template in exempt with the reason")
				}
				if fixedName[f.path] == "" && section.MatchString(text) && !c.ownsArchive(text) {
					findings = append(findings, f.path+": the archive has a fixed name: take serverName from the chart's cnpgArchiveName, which keeps the name of the live Cluster and forms a new one when there is none; a Cluster made again never archives into its old archive")
				}
				if section.MatchString(text) {
					for name, set := range checksumEnv {
						if !set.MatchString(text) {
							findings = append(findings, f.path+": a CloudNativePG Cluster that archives without "+name+"=when_required in its env: an S3-compatible store may refuse every upload; the chart's cnpgBackupSpec sets it")
						}
					}
				}
				if fixedName[f.path] == "" && section.MatchString(text) && (!waits.MatchString(text) || optional.MatchString(text)) {
					findings = append(findings, f.path+": a CloudNativePG Cluster that archives and does not wait for the login of its store: "+waitHint)
				}
				reached := c.reach(f.body)
				scheduled, recorded := hasKind(reached, "ScheduledBackup"), hasRecord(reached)
				for _, other := range c.files {
					if other.path != f.path && filepath.Dir(other.path) == filepath.Dir(f.path) && !strings.Contains(other.body, "cnpgBackupSchedule") {
						scheduled = scheduled || hasKind(other.body, "ScheduledBackup")
						recorded = recorded || hasRecord(other.body)
					}
				}
				if !scheduled {
					findings = append(findings, f.path+": a CloudNativePG Cluster without a ScheduledBackup: the log archive alone restores nothing")
				}
				if scheduled && !recorded && fixedName[f.path] == "" {
					findings = append(findings, f.path+": no record of the archives' names: render the ConfigMap <cluster>-archives (label backup-archives, helm.sh/resource-policy: keep) beside the ScheduledBackup")
				}
			}
		}
	}
	return findings, with, clusters, used
}

// judgeSlot returns what the kit release misses of the object store.
func judgeSlot(path, text string) (findings []string) {
	for _, key := range []string{"bucket", "endpoint"} {
		// One valuesFrom entry: from its "- " to the next one.
		re := regexp.MustCompile(`(?m)^(\s*)- (?:.*\n)(?:\s+[^-\s].*\n)*?\s+targetPath:\s*\S*backup\.objectStore\.` + key + `\s*\n(?:\s+[^-\s].*\n?)*`)
		entry := re.FindString(text)
		switch {
		case entry == "":
			findings = append(findings, path+": no valuesFrom entry with targetPath <path>.backup.objectStore."+key+": the release installs its database without a backup")
		case regexp.MustCompile(`(?m)^\s+optional:\s*true`).MatchString(entry):
			findings = append(findings, path+": the entry of backup.objectStore."+key+" is optional: without the Secret the database is installed without a backup, silently")
		}
	}
	region := false
	for _, m := range backupKey.FindAllStringSubmatchIndex(text, -1) {
		indent := m[3] - m[2]
		for _, line := range strings.Split(text[m[1]:], "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if len(line)-len(strings.TrimLeft(line, " ")) <= indent {
				break
			}
			region = region || regexp.MustCompile(`^\s+region:\s*\S`).MatchString(line)
		}
	}
	if !region {
		findings = append(findings, path+": no backup.region: it is the first part of the backup's path, and the chart refuses a bucket without it")
	}
	return findings
}

func run(root string, exempt, noKit map[string]string) (findings []string, summary string, err error) {
	charts, err := readCharts(root)
	if err != nil {
		return nil, "", err
	}
	findings, with, clusters, used := judgeCharts(charts, exempt)
	if clusters == 0 {
		return nil, "", fmt.Errorf("no CloudNativePG Cluster in a chart under %s", root)
	}
	images, err := judgeImages(root)
	if err != nil {
		return nil, "", err
	}
	findings = append(findings, images...)
	slots, err := filepath.Glob(filepath.Join(root, kitDir, "*.yaml"))
	if err != nil {
		return nil, "", err
	}
	if len(slots) == 0 {
		return nil, "", fmt.Errorf("no kit release under %s", filepath.Join(root, kitDir))
	}
	installed, releases := map[string]bool{}, 0
	for _, p := range slots {
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the tree
		if err != nil {
			return nil, "", err
		}
		for _, doc := range separator.Split(lineNote.ReplaceAllString(string(b), ""), -1) {
			m := kitChart.FindStringSubmatch(doc)
			if m == nil || !with[m[1]] {
				continue
			}
			if name := releaseName.FindStringSubmatch(doc); name != nil && noInstance[name[1]] != "" && switchedOff.MatchString(doc) {
				continue
			}
			installed[m[1]] = true
			releases++
			findings = append(findings, judgeSlot(kitDir+"/"+filepath.Base(p), doc)...)
		}
	}
	var ordered []string
	needless := map[string]bool{}
	for _, c := range charts {
		if !with[c.name] || installed[c.name] {
			continue
		}
		missing := judgeOrdered(c)
		switch {
		case len(missing) == 0:
			ordered, needless[c.name] = append(ordered, c.name), true
		case noKit[c.name] == "":
			findings = append(findings, missing...)
		}
	}
	for name := range noKit {
		if !with[name] || installed[name] || needless[name] {
			findings = append(findings, name+": stands in noKit without need: it has no Cluster, or a kit release or its Blueprint turns its backup on")
		}
	}
	for path := range exempt {
		if !used[path] {
			findings = append(findings, path+": stands in exempt without need: it holds no Cluster without a backup section")
		}
	}
	sort.Strings(findings)
	return findings, fmt.Sprintf("%d Cluster templates in %d charts, %d kit releases; %d exempt, %d without a backup; %s", clusters, len(with), releases, len(exempt), len(noKit), describe(ordered)), nil
}

func main() {
	root := flag.String("root", "../..", "the tree to read")
	render := flag.String("render", "", "directory of the kit's render (KIT_RENDER_DIR of scripts/check-freshprov-image-registry.sh)")
	flag.Parse()
	if *render != "" {
		os.Exit(runRender(*root, *render, os.Stdout, os.Stderr))
	}
	findings, summary, err := run(*root, exempt, noKit)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cnpg-backup: nothing was judged:", err)
		os.Exit(2)
	}
	findings = append(findings, judgeRunTime(*root, atRunTime)...)
	findings = append(findings, judgeSources(*root, atRunTime, otherObjects)...)
	for _, f := range findings {
		fmt.Println("FAIL", f)
	}
	if len(findings) > 0 {
		fmt.Printf("cnpg-backup: %d findings (%s)\n", len(findings), summary)
		os.Exit(1)
	}
	fmt.Printf("cnpg-backup: every Cluster has a backup section, an archive of its own life, a schedule, a record, the checksum settings, a wait for its login and a pinned image (%s)\n", summary)
}
