package main

// Rule R3: the build of an image of the kit ends with its copy in the parent
// registry.
//
// A new installation reads the images of the bootstrap kit from the parent
// registry, never from the registry a build publishes to. The reusable workflow
// CopyUses is the copy step. A build that publishes and does not call it leaves
// a pin whose image a first boot cannot pull.

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	// CopyUses is the uses: value of the job that copies published images into
	// the parent registry.
	CopyUses = "./.github/workflows/warmup-bastion-harbor.yaml"
	// KitSlots is the folder whose HelmReleases name the charts of the kit.
	KitSlots = "clusters/_template/bootstrap-kit"
	// KitTree is the folder of the manifests a new installation applies.
	KitTree = "clusters/_template"
)

var (
	// A slot names a chart it installs (chart:) or the chart repository an
	// Organization's Application is installed from (name:).
	kitChartRE  = regexp.MustCompile(`^\s*(?:chart|name):\s*["']?(bp-[a-z0-9-]+)`)
	chartNameRE = regexp.MustCompile(`(?m)^name:\s*["']?([a-z0-9-]+)`)
	needsOutRE  = regexp.MustCompile(`\$\{\{[^}]*\bneeds\.([A-Za-z0-9_-]+)\.outputs\.`)
	subChartRE  = regexp.MustCompile(`^\s*repository:\s*["']?file://([^"'\s]+)`)
	orgImageRE  = regexp.MustCompile(`\.images\.organization\s*\}\}/([a-z0-9-]+)`)
	composedRE  = regexp.MustCompile(`^-?(?:\$|\{)`)
)

// kitImages maps each first-party image the kit can name, whatever the shape of
// its pin and also behind a switch, to the first line that names it: the charts
// the kit's slots name with their sub-charts in this repository, and the
// manifests of the kit itself.
func kitImages(fsys fs.FS) (map[string]site, error) {
	charts := map[string]bool{}
	folders := map[string]bool{}
	subs := map[string][]string{}
	type file struct {
		path string
		ls   []string
	}
	var files []file
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".github", "docs", "node_modules", "tests":
				return fs.SkipDir
			}
			return nil
		}
		inKit := strings.HasPrefix(p, KitTree+"/")
		if !inKit && !strings.Contains(p, "/chart/") {
			return nil
		}
		switch path.Ext(p) {
		case ".yaml", ".yml", ".tpl":
		default:
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		f := file{path: p, ls: lines(string(b))}
		files = append(files, f)
		if strings.HasPrefix(p, KitSlots+"/") {
			for _, l := range f.ls {
				if m := kitChartRE.FindStringSubmatch(l); m != nil {
					charts[m[1]] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.path, "/chart/Chart.yaml") {
			continue
		}
		folder := strings.TrimSuffix(f.path, "Chart.yaml")
		for _, l := range f.ls {
			if m := subChartRE.FindStringSubmatch(l); m != nil {
				subs[folder] = append(subs[folder], path.Join(folder, m[1])+"/")
			}
		}
		if m := chartNameRE.FindStringSubmatch(strings.Join(f.ls, "\n")); m != nil && charts[m[1]] {
			folders[folder] = true
		}
	}
	var todo []string
	for f := range folders {
		todo = append(todo, f)
	}
	for len(todo) > 0 {
		f := todo[0]
		todo = todo[1:]
		for _, s := range subs[f] {
			if !folders[s] {
				folders[s] = true
				todo = append(todo, s)
			}
		}
	}
	out := map[string]site{}
	for _, f := range files {
		at := strings.Index(f.path, "/chart/")
		if !strings.HasPrefix(f.path, KitTree+"/") && !folders[f.path[:at+len("/chart/")]] {
			continue
		}
		for i, l := range f.ls {
			if isComment(l) {
				continue
			}
			var names []string
			for _, m := range siteRefRE.FindAllStringSubmatch(l, -1) {
				names = append(names, m[1])
			}
			for _, m := range orgImageRE.FindAllStringSubmatch(l, -1) {
				names = append(names, "openova-io/openova/"+m[1])
			}
			for _, n := range names {
				if _, ok := out[n]; !ok {
					out[n] = site{file: f.path, line: i + 1}
				}
			}
		}
	}
	return out, nil
}

// published lists the images of the kit a publish step names. A name the
// workflow composes (services-${{ matrix.service }}) stands for every image of
// the kit that begins so.
func (w *workflow) published(j *job, s step, kit map[string]site) []string {
	seen := map[string]bool{}
	for _, r := range w.repos(j, s) {
		if _, ok := kit[r]; ok {
			seen[r] = true
		}
	}
	text := strings.Join(w.ls[j.start:j.end], "\n")
	all := map[string]string{}
	for _, t := range j.steps {
		for k, v := range t.env {
			all[k] = v
		}
	}
	text = strings.ToLower(subst(text, all, j.env, w.env))
	for _, m := range repoRE.FindAllStringSubmatchIndex(text, -1) {
		rest := text[m[1]:]
		if !strings.HasPrefix(rest, "-") || !composedRE.MatchString(rest) {
			continue
		}
		for r := range kit {
			if strings.HasPrefix(r, text[m[2]:m[3]]+"-") {
				seen[r] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// copyJob is a job that calls the copy step.
type copyJob struct {
	name  string
	line  int             // 1-based
	reads map[string]bool // the jobs whose outputs its with: hands on
}

func (w *workflow) copyJobs() []copyJob {
	var out []copyJob
	for _, jn := range w.order {
		j := w.jobs[jn]
		for i := j.start + 1; i < j.end; i++ {
			l := w.ls[i]
			m := keyValRE.FindStringSubmatch(l)
			if isComment(l) || indent(l) != 4 || m == nil || m[1] != "uses" || clean(m[2]) != CopyUses {
				continue
			}
			c := copyJob{name: jn, line: i + 1, reads: map[string]bool{}}
			for _, l := range w.ls[j.start:j.end] {
				if isComment(l) || indent(l) <= 4 {
					continue
				}
				for _, m := range needsOutRE.FindAllStringSubmatch(l, -1) {
					c.reads[m[1]] = true
				}
			}
			out = append(out, c)
		}
	}
	return out
}

// judgeCopy records whether a job of the workflow copies the image the job
// publishes: it waits for the publish, waits on nothing the image does not
// depend on, and is handed the output of the publishing job. The last one
// matters because the new pin is held for the next cut: the list a checkout
// renders still names the old image.
func (w *workflow) judgeCopy(r *Report, j *job, at int, repo string, st site, copies []copyJob) {
	why := "no job of this workflow calls the copy step (" + CopyUses + ")"
	up := w.closure(j.name)
	for _, c := range copies {
		down := w.closure(c.name)
		if !down[j.name] {
			why = fmt.Sprintf("the job that calls the copy step (%s, line %d) does not wait for job %s", c.name, c.line, j.name)
			continue
		}
		if !c.reads[j.name] {
			why = fmt.Sprintf("the job that calls the copy step (%s, line %d) is not handed an output of job %s: the new pin is held for the next cut, so the list of the checkout still names the old image", c.name, c.line, j.name)
			continue
		}
		var extra []string
		for k := range down {
			if k != c.name && !up[k] {
				extra = append(extra, k)
			}
		}
		if len(extra) == 0 {
			r.Copied = append(r.Copied, fmt.Sprintf("%s job %s: ghcr.io/%s, copied by job %s at line %d", w.file, j.name, repo, c.name, c.line))
			return
		}
		sort.Strings(extra)
		why = fmt.Sprintf("the job that calls the copy step (%s, line %d) also waits on job %s, which is not upstream of %s: a failure there leaves the published image without its copy", c.name, c.line, strings.Join(extra, ", "), j.name)
	}
	r.Findings = append(r.Findings, Finding{"R3", fmt.Sprintf("%s:%d", w.file, at+1), fmt.Sprintf("job %s publishes ghcr.io/%s, which the kit names at %s:%d, but %s", j.name, repo, st.file, st.line, why)})
}
