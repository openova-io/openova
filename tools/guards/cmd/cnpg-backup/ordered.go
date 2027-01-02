package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Databases that no kit release installs (rules 4 and 10 of main.go): an Organization orders them, and the
// platform orders their backup with them (decision record 0083).

// atRunTime names the source of a release that a controller makes at run time and that installs a chart with a
// Cluster, with what it installs.
var atRunTime = map[string]string{
	"core/controllers/organization/internal/gitops/org_agent_runtime.go": "the agent runtime of every Organization (bp-kagent)",
}

var (
	bucketEntry  = regexp.MustCompile(`(?m)^    - capability:\s*["']?object-storage["']?[ ]*\n(?:(?:      .*)?\n)*`)
	backupOf     = regexp.MustCompile(`(?m)^      backupOf:\s*["']?([a-z0-9-]+)["']?\s*$`)
	ownDatabase  = regexp.MustCompile(`(?m)^    databaseClusters:[ ]*\n(?:(?:      .*)?\n)*?      default:\s*["']?([a-z0-9-]+)["']?\s*$`)
	takesBinding = regexp.MustCompile(`\.Values\.backup\b`)
)

// judgeOrdered returns what a chart outside the kit misses of a backup the platform can order: an entry of its
// Blueprint's spec.requires for the bucket of its own database, and a Cluster that takes the archive from the
// values the binding of that entry sets.
func judgeOrdered(c chart) (findings []string) {
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(c.dir), "blueprint.yaml")) // #nosec G304 -- a file of the tree
	if err != nil {
		return []string{c.name + ": a chart with a CloudNativePG Cluster that no kit release installs and no Blueprint describes: nothing orders its backup; name it in noKit with the reason"}
	}
	text := strip(string(raw)) + "\n"
	database, ordered := "", false
	if m := ownDatabase.FindStringSubmatch(text); m != nil {
		database = m[1]
	}
	for _, entry := range bucketEntry.FindAllString(text, -1) {
		if m := backupOf.FindStringSubmatch(entry); m != nil {
			ordered = ordered || m[1] == database
		}
	}
	if !ordered {
		findings = append(findings, fmt.Sprintf("%s: a chart with a CloudNativePG Cluster that no kit release installs, and its Blueprint orders no backup of it: add the object-storage entry with backupOf: %s to spec.requires (databaseClusters.default names the database), or name the chart in noKit with the reason", c.name, database))
	}
	for _, f := range c.files {
		if hasKind(f.body, "Cluster") && !takesBinding.MatchString(f.body) {
			findings = append(findings, f.path+": the Cluster takes its archive from other values than .Values.backup, where the binding of the Blueprint's backupOf entry sets it: the database is installed without a backup")
		}
	}
	return findings
}

// judgeRunTime returns what each release made at run time misses of the object store.
func judgeRunTime(root string, sources map[string]string) (findings []string) {
	for path, what := range sources {
		raw, err := os.ReadFile(filepath.Join(root, path)) // #nosec G304 -- a file of the tree
		if err != nil {
			findings = append(findings, path+": stands in atRunTime and cannot be read, so nobody judges "+what)
			continue
		}
		text := string(raw)
		for _, key := range []string{"bucket", "endpoint"} {
			if !regexp.MustCompile(`(?m)^\s+targetPath:\s*\S*backup\.objectStore\.` + key + `\s*$`).MatchString(text) {
				findings = append(findings, path+": no valuesFrom entry with targetPath <path>.backup.objectStore."+key+": "+what+" gets a database without a backup")
			}
		}
		if !regexp.MustCompile(`(?m)^\s+backup:\s*\n\s+region:\s*\S`).MatchString(text) {
			findings = append(findings, path+": no backup.region: "+what+" gets a database whose chart refuses the bucket")
		}
	}
	sort.Strings(findings)
	return findings
}

// describe is the part of the summary that names how the databases outside the kit are covered.
func describe(ordered []string) string {
	if len(ordered) == 0 {
		return "none ordered by a Blueprint"
	}
	sort.Strings(ordered)
	return "ordered by their Blueprint: " + strings.Join(ordered, ", ")
}
