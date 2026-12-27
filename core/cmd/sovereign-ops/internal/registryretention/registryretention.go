// Package registryretention implements sovereign-ops registry-retention
// (SOV-623): it brings the retention rules of a Harbor's hosted first-party
// projects to the state its chart values declare, and reads them back. The
// schedule of the garbage collection is a decision of its own: it works on the
// whole registry, the caches included, and is left alone unless it is enabled.
//
// It is a level-triggered reconcile: every run compares what Harbor stores with
// what is wanted, writes only a difference and reads it again, so a second run
// changes nothing and a schedule removed by hand returns with the next run. It
// deletes no artifact itself and starts neither a retention run nor a
// collection: Harbor's own scheduler does, at the declared hours.
//
// Harbor goes on by the last rules it holds, so rules must not outlive the run
// that keeps their list of releases current. Every policy written here carries
// ownMark. A run that fails or is cut removes the policies with that mark, the
// next good run writes them again; "registry-retention withdraw" does the same
// when the feature is switched off, and removes the collection's schedule it
// set; "registry-retention withdraw-collection" removes that schedule alone. A
// policy without the mark is never removed.
//
// A pull-through project (a cache of an upstream registry) is never governed.
// Every configured project, and the project of every bill of materials, is read
// first; one that is a cache ends the run before anything is written, and before
// a bill is read, because a read through a cache makes Harbor fetch and store.
//
// What a release names is kept for good: the bills of materials in releaseBills
// are read and the tags of their artifacts written into a rule. A bill that
// cannot be read fails the run.
package registryretention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// AdminLoginFile holds the admin password, mounted from OpenBao (SEC-343).
const AdminLoginFile = "/etc/harbor-admin/HARBOR_ADMIN_PASSWORD"

const (
	pageSize = 1000
	maxBody  = 16 << 20
	untagged = `{"untagged":true}`

	// ownMark is a tag pattern of every policy written here and the only sign by
	// which a stored policy is taken for one: Harbor's policies have no name.
	ownMark = "written-by-registry-retention"

	// signatures are the tags of signatures and attestations.
	signatures = "sha256-*"

	// withdrawTime bounds the removal after a run that failed or was cut.
	withdrawTime = 2 * time.Minute
)

var (
	projectRe    = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	repositoryRe = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+$`)
	repoGlobRe   = regexp.MustCompile(`^[a-z0-9*][a-z0-9._*/-]*$`)
	tagGlobRe    = regexp.MustCompile(`^[A-Za-z0-9_*][A-Za-z0-9._*-]*$`)
	digestRe     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Config is the declared state, the JSON of the variable REGISTRY_RETENTION.
type Config struct {
	// Projects are the hosted first-party projects that get the rules.
	Projects []string `json:"projects"`
	// ProxyProjects are the names the chart declares as caches. They are
	// refused even where Harbor holds the project as a hosted one.
	ProxyProjects []string `json:"proxyProjects"`
	// ReleaseBills are the repositories, project included, whose tags are
	// releases' bills of materials.
	ReleaseBills []string `json:"releaseBills"`
	// ReleasesNamedByKeepTags states that no bill lies in this registry and
	// that KeepTags name the releases.
	ReleasesNamedByKeepTags bool `json:"releasesNamedByKeepTags"`
	// KeepTags are tag patterns that are kept whatever their age.
	KeepTags []string `json:"keepTags"`
	// ExcludeRepositories are repository patterns, without the project, that no
	// rule matches: Harbor's retention never touches such a repository.
	ExcludeRepositories []string `json:"excludeRepositories"`
	PulledWithinDays    int      `json:"pulledWithinDays"`
	PushedWithinDays    int      `json:"pushedWithinDays"`
	NewestPerRepository int      `json:"newestPerRepository"`
	RetentionCron       string   `json:"retentionCron"`
	// Collection is the registry-wide garbage collection, a decision of its own.
	Collection Collection `json:"collection"`
}

// Collection is the declared schedule of the garbage collection. It works on
// the whole registry, so it also frees unreferenced layers inside the caches of
// upstream registries.
type Collection struct {
	Enabled bool   `json:"enabled"`
	Cron    string `json:"cron"`
	Workers int    `json:"workers"`
}

func (c Config) validate() error {
	if len(c.Projects) == 0 {
		return errors.New("projects is empty: name the hosted projects to govern")
	}
	for _, p := range c.Projects {
		if !projectRe.MatchString(p) {
			return fmt.Errorf("projects: %q is not a project name", p)
		}
	}
	if (len(c.ReleaseBills) == 0) != c.ReleasesNamedByKeepTags {
		return errors.New("name the repositories of the releases' bills in releaseBills, or set releasesNamedByKeepTags, and not both")
	}
	for _, b := range c.ReleaseBills {
		if !repositoryRe.MatchString(b) {
			return fmt.Errorf("releaseBills: %q is not <project>/<repository>", b)
		}
	}
	if len(c.KeepTags) == 0 {
		return errors.New("keepTags is empty")
	}
	for _, t := range c.KeepTags {
		if !tagGlobRe.MatchString(t) {
			return fmt.Errorf("keepTags: %q is not a tag pattern", t)
		}
	}
	if c.ReleasesNamedByKeepTags && !slices.ContainsFunc(c.KeepTags, namesReleases) {
		return errors.New("releasesNamedByKeepTags is true, but keepTags name no release: stable, latest and sha256-* are moving tags and signatures; add the tags that the releases carry")
	}
	for _, r := range c.ExcludeRepositories {
		if !repoGlobRe.MatchString(r) {
			return fmt.Errorf("excludeRepositories: %q is not a repository pattern", r)
		}
	}
	if c.PulledWithinDays < 1 || c.PushedWithinDays < 1 || c.NewestPerRepository < 1 {
		return errors.New("pulledWithinDays, pushedWithinDays and newestPerRepository must each be 1 or more")
	}
	if c.Collection.Workers < 1 || c.Collection.Workers > 10 {
		return errors.New("collection.workers must be 1 to 10")
	}
	for name, cron := range map[string]string{"retentionCron": c.RetentionCron, "collection.cron": c.Collection.Cron} {
		if len(strings.Fields(cron)) != 6 {
			return fmt.Errorf("%s: %q does not have the six fields of a Harbor schedule (seconds first)", name, cron)
		}
	}
	return nil
}

// namesReleases says whether a tag pattern may name releases.
func namesReleases(tag string) bool {
	return tag != "stable" && tag != "latest" && !strings.HasPrefix(tag, "sha256-")
}

// ConfigFrom reads Harbor's address and the declared state.
func ConfigFrom(getenv func(string) string) (string, Config, error) {
	var c Config
	core, raw := strings.TrimSuffix(getenv("HARBOR_CORE_URL"), "/"), getenv("REGISTRY_RETENTION")
	if core == "" || raw == "" {
		return "", c, errors.New("the variables HARBOR_CORE_URL and REGISTRY_RETENTION must both be set")
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return "", c, fmt.Errorf("REGISTRY_RETENTION: %w", err)
	}
	if err := c.validate(); err != nil {
		return "", c, fmt.Errorf("REGISTRY_RETENTION: %w", err)
	}
	return core, c, nil
}

type wiring struct {
	getenv    func(string) string
	client    *http.Client
	adminFile string
}

var production = wiring{getenv: os.Getenv, client: &http.Client{Timeout: 60 * time.Second}, adminFile: AdminLoginFile}

// Main is the subcommand registry-retention.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return production.main(ctx, args, stderr)
}

func (w wiring) main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	mode := strings.Join(args, " ")
	if mode != "" && mode != "withdraw" && mode != "withdraw-collection" {
		return nil, errors.New("usage: registry-retention [withdraw|withdraw-collection]")
	}
	_, c, refused := ConfigFrom(w.getenv)
	core := strings.TrimSuffix(w.getenv("HARBOR_CORE_URL"), "/")
	if core == "" {
		return nil, refused
	}
	b, err := os.ReadFile(filepath.Clean(w.adminFile))
	if err != nil {
		return nil, fmt.Errorf("the admin password: %w", err)
	}
	admin := strings.TrimSpace(string(b))
	if admin == "" {
		return nil, fmt.Errorf("the admin password: %s is empty", w.adminFile)
	}
	if mode == "" && refused == nil {
		return Ensure(ctx, core, c, w.client, admin, stderr)
	}
	// A state that this version refuses still names the caches and the schedule.
	c = Config{}
	unreadable := json.Unmarshal([]byte(w.getenv("REGISTRY_RETENTION")), &c)
	r := &run{core: core, cfg: c, client: w.client, admin: admin, log: stderr}
	if mode == "" {
		return r.out, r.failed(ctx, refused)
	}
	if unreadable != nil {
		r.say("the declared state is not readable: a collection schedule it may have set is left as it is")
	}
	if mode == "withdraw" {
		removed, err := r.withdraw(ctx, nil)
		if err != nil {
			return r.out, err
		}
		if len(removed) == 0 {
			r.say("nothing to do: this registry holds no retention rules written by this command")
		}
	}
	return r.out, r.withdrawCollection(ctx)
}

type run struct {
	core   string
	cfg    Config
	client *http.Client
	admin  string
	log    io.Writer
	out    []string
	// written holds the projects whose rules this very run wrote.
	written map[int64]bool
}

func (r *run) say(format string, a ...any) {
	ev := fmt.Sprintf(format, a...)
	r.out = append(r.out, ev)
	_, _ = fmt.Fprintf(r.log, "registry-retention: %s\n", ev)
}

// Ensure brings the rules, and the collection's schedule where it is enabled, to
// c and returns one evidence line per fact it read back. When the rules cannot
// be brought there, it removes those that this command wrote.
func Ensure(ctx context.Context, core string, c Config, client *http.Client, admin string, log io.Writer) ([]string, error) {
	r := &run{core: core, cfg: c, client: client, admin: admin, log: log}
	if err := r.ensureRules(ctx); err != nil {
		return r.out, r.failed(ctx, err)
	}
	if !c.Collection.Enabled {
		return r.out, nil
	}
	return r.out, r.ensureCollection(ctx)
}

func (r *run) ensureRules(ctx context.Context) error {
	// Every project is judged before the first write and the first bill.
	names := slices.Clone(r.cfg.Projects)
	for _, b := range r.cfg.ReleaseBills {
		p, _, _ := strings.Cut(b, "/")
		names = append(names, p)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	projects := map[string]project{}
	for _, n := range names {
		p, err := r.project(ctx, n)
		if err != nil {
			return err
		}
		projects[n] = p
	}

	named, err := r.releaseTags(ctx)
	if err != nil {
		return err
	}
	governed := slices.Clone(r.cfg.Projects)
	slices.Sort(governed)
	for _, n := range slices.Compact(governed) {
		if err := r.ensureRetention(ctx, projects[n], named[n]); err != nil {
			return err
		}
	}
	// A project that is no longer declared does not keep yesterday's rules.
	_, err = r.withdraw(ctx, governed)
	return err
}

// failed removes the rules of this command after a run that did not bring them
// up to date, also when that run was cut, and returns cause with what became of
// them.
func (r *run) failed(ctx context.Context, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), withdrawTime)
	defer cancel()
	removed, err := r.withdraw(ctx, nil)
	switch {
	case err != nil:
		return fmt.Errorf("%w; the retention rules could not be removed everywhere, so Harbor may go on deleting by them: %w", cause, err)
	case len(removed) > 0:
		return fmt.Errorf("%w (the retention rules of %s are removed until a run succeeds)", cause, strings.Join(removed, ", "))
	}
	return fmt.Errorf("%w (nothing was written)", cause)
}

// withdraw removes every retention policy that this command wrote, but for the
// projects in keep, and returns the names of the projects. It goes on after a
// policy that it cannot remove. A cache's policy is not even read.
func (r *run) withdraw(ctx context.Context, keep []string) ([]string, error) {
	const perPage = 100 // the most that Harbor gives
	var removed []string
	var all []project
	for page := 1; ; page++ {
		var some []project
		if _, err := r.api(ctx, "list the projects", http.MethodGet, fmt.Sprintf("/projects?page=%d&page_size=%d", page, perPage), nil, &some, http.StatusOK); err != nil {
			return nil, err
		}
		all = append(all, some...)
		if len(some) < perPage {
			break
		}
	}
	var errs []error
	for _, p := range all {
		if p.Metadata.RetentionID == "" || slices.Contains(keep, p.Name) || p.RegistryID > 0 ||
			strings.HasPrefix(p.Name, "proxy-") || slices.Contains(r.cfg.ProxyProjects, p.Name) {
			continue
		}
		gone, err := r.withdrawOne(ctx, p)
		if err != nil {
			errs = append(errs, err)
		} else if gone {
			removed = append(removed, p.Name)
			r.say("the retention rules of project %s are removed and read back as gone", p.Name)
		}
	}
	return removed, errors.Join(errs...)
}

func (r *run) withdrawOne(ctx context.Context, p project) (bool, error) {
	id, err := strconv.ParseInt(p.Metadata.RetentionID, 10, 64)
	if err != nil {
		return false, fmt.Errorf("project %s has no valid retention id", p.Name)
	}
	path := fmt.Sprintf("/retentions/%d", id)
	var stored policy
	if _, err := r.api(ctx, "read the retention rules of project "+p.Name, http.MethodGet, path, nil, &stored, http.StatusOK, http.StatusNotFound); err != nil {
		return false, err
	}
	if !stored.own() && !r.written[p.ID] {
		return false, nil
	}
	if _, err := r.api(ctx, "remove the retention rules of project "+p.Name, http.MethodDelete, path, nil, nil, http.StatusOK); err != nil {
		return false, err
	}
	after, err := r.project(ctx, p.Name)
	if err != nil {
		return false, err
	}
	if after.Metadata.RetentionID != "" {
		return false, fmt.Errorf("project %s still has retention rules after they were removed", p.Name)
	}
	return true, nil
}

// own says whether this command wrote the policy.
func (p policy) own() bool {
	for _, r := range p.Rules {
		for _, s := range r.TagSelectors {
			if strings.Contains(s.Pattern, ownMark) {
				return true
			}
		}
	}
	return false
}

type project struct {
	ID         int64  `json:"project_id"`
	Name       string `json:"name"`
	RegistryID int64  `json:"registry_id"`
	Metadata   struct {
		RetentionID string `json:"retention_id"`
	} `json:"metadata"`
}

// project reads one project and refuses a cache: one with an upstream registry,
// one the chart declares as a cache, and one with the name of a cache.
func (r *run) project(ctx context.Context, name string) (project, error) {
	var p project
	if strings.HasPrefix(name, "proxy-") || slices.Contains(r.cfg.ProxyProjects, name) {
		return p, fmt.Errorf("project %s is a pull-through project by its name: this command never governs or reads one", name)
	}
	what := "read project " + name
	status, err := r.api(ctx, what, http.MethodGet, "/projects/"+url.PathEscape(name), nil, &p, http.StatusOK, http.StatusNotFound)
	switch {
	case err != nil:
		return p, err
	case status == http.StatusNotFound:
		return p, fmt.Errorf("%s: this registry has no such project", what)
	case p.RegistryID > 0:
		return p, fmt.Errorf("project %s is a pull-through project (it has an upstream registry): this command never governs or reads one", name)
	case p.Name != name || p.ID < 1:
		return p, fmt.Errorf("%s: the answer names another project", what)
	}
	return p, nil
}

// releaseTags returns, per governed project, the tags under which this registry
// holds the artifacts that the bills name.
func (r *run) releaseTags(ctx context.Context) (map[string][]string, error) {
	named := map[string][]string{}
	seen := map[string]bool{}
	for _, bill := range r.cfg.ReleaseBills {
		login, err := r.pullLogin(ctx, bill)
		if err != nil {
			return nil, err
		}
		tags, err := r.tags(ctx, login, bill)
		if err != nil {
			return nil, err
		}
		bills, names, here := 0, 0, 0
		for _, tag := range tags {
			// Signatures and attestations are tags of the same repository.
			if strings.HasPrefix(tag, "sha256-") {
				continue
			}
			rel, err := r.bill(ctx, login, bill, tag)
			if err != nil {
				return nil, err
			}
			bills++
			for _, a := range append(rel.Artifacts, release.Artifact{Path: rel.Kit.Path, Digest: rel.Kit.Digest}) {
				name, repo, _ := strings.Cut(a.Path, "/")
				if seen[a.Path+"@"+a.Digest] || !slices.Contains(r.cfg.Projects, name) {
					continue
				}
				seen[a.Path+"@"+a.Digest] = true
				held, found, err := r.artifactTags(ctx, name, repo, a.Digest)
				if err != nil {
					return nil, err
				}
				names++
				if found {
					here++
				}
				named[name] = append(append(named[name], a.Tags...), held...)
			}
		}
		if bills == 0 {
			return nil, fmt.Errorf("the repository %s holds no bill of materials: what the releases name is unknown", bill)
		}
		r.say("%s: %d bills of materials read; of the %d artifacts they name in the governed projects this registry holds %d", bill, bills, names, here)
	}
	for n := range named {
		slices.Sort(named[n])
		named[n] = slices.Compact(named[n])
	}
	return named, nil
}

// artifactTags returns the tags of one artifact and whether it is held here.
func (r *run) artifactTags(ctx context.Context, project, repo, digest string) ([]string, bool, error) {
	var a struct {
		Tags []struct {
			Name string `json:"name"`
		} `json:"tags"`
	}
	path := fmt.Sprintf("/projects/%s/repositories/%s/artifacts/%s?with_tag=true",
		url.PathEscape(project), url.PathEscape(url.PathEscape(repo)), url.PathEscape(digest))
	what := fmt.Sprintf("read the tags of %s/%s@%s", project, repo, digest)
	status, err := r.api(ctx, what, http.MethodGet, path, nil, &a, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, false, err
	}
	var out []string
	for _, t := range a.Tags {
		out = append(out, t.Name)
	}
	return out, status == http.StatusOK, nil
}

// pullLogin asks Harbor for a token that may pull one repository.
func (r *run) pullLogin(ctx context.Context, repo string) (string, error) {
	var t struct {
		Token string `json:"token"`
	}
	q := url.Values{"service": {"harbor-registry"}, "scope": {"repository:" + repo + ":pull"}}
	what := "ask for a pull token of " + repo
	if _, err := r.json(ctx, what, http.MethodGet, r.core+"/service/token?"+q.Encode(), nil, &t, http.StatusOK); err != nil {
		return "", err
	}
	if t.Token == "" {
		return "", fmt.Errorf("%s: the answer holds none", what)
	}
	return t.Token, nil
}

func (r *run) tags(ctx context.Context, login, repo string) ([]string, error) {
	var all []string
	last := ""
	for {
		q := url.Values{"n": {strconv.Itoa(pageSize)}}
		if last != "" {
			q.Set("last", last)
		}
		what := "list the tags of " + repo
		b, err := r.pull(ctx, what, login, "/v2/"+repo+"/tags/list?"+q.Encode(), "")
		if err != nil {
			return nil, err
		}
		var page struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		all = append(all, page.Tags...)
		if len(page.Tags) < pageSize {
			return all, nil
		}
		next := page.Tags[len(page.Tags)-1]
		if next == last {
			return nil, fmt.Errorf("%s: the registry repeats a page", what)
		}
		last = next
	}
}

// bill reads one release's bill of materials: an artifact with one layer, its
// release.yaml. A signature is not checked: a bill read here can only cause more
// to be kept.
func (r *run) bill(ctx context.Context, login, repo, tag string) (*release.Release, error) {
	what := "read the bill " + repo + ":" + tag
	b, err := r.pull(ctx, what, login, "/v2/"+repo+"/manifests/"+url.PathEscape(tag), "application/vnd.oci.image.manifest.v1+json")
	if err != nil {
		return nil, err
	}
	var m struct {
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.Layers) != 1 || !digestRe.MatchString(m.Layers[0].Digest) {
		return nil, fmt.Errorf("%s: it does not hold one layer, release.yaml", what)
	}
	y, err := r.pull(ctx, what, login, "/v2/"+repo+"/blobs/"+m.Layers[0].Digest, "")
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(y)) != m.Layers[0].Digest {
		return nil, fmt.Errorf("%s: release.yaml does not have the digest its manifest names", what)
	}
	rel, err := release.Parse(y)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return rel, nil
}

type selector struct {
	Kind       string `json:"kind"`
	Decoration string `json:"decoration"`
	Pattern    string `json:"pattern"`
	Extras     string `json:"extras,omitempty"`
}

type rule struct {
	ID             int                   `json:"id,omitempty"`
	Priority       int                   `json:"priority,omitempty"`
	Disabled       bool                  `json:"disabled"`
	Action         string                `json:"action"`
	Template       string                `json:"template"`
	Params         map[string]any        `json:"params"`
	TagSelectors   []selector            `json:"tag_selectors"`
	ScopeSelectors map[string][]selector `json:"scope_selectors"`
}

type policy struct {
	ID        int64  `json:"id,omitempty"`
	Algorithm string `json:"algorithm"`
	Rules     []rule `json:"rules"`
	Trigger   struct {
		Kind     string         `json:"kind"`
		Settings map[string]any `json:"settings"`
	} `json:"trigger"`
	Scope struct {
		Level string `json:"level"`
		Ref   int64  `json:"ref"`
	} `json:"scope"`
}

// tagPattern joins patterns into one that matches any of them.
func tagPattern(tags []string) string {
	if len(tags) == 1 {
		return tags[0]
	}
	return "{" + strings.Join(tags, ",") + "}"
}

// policyFor returns the complete retention policy of one project. Harbor keeps
// an artifact that any one rule retains, and an artifact without a tag matches
// every rule, so the first keeps all of those: they are named by digest only.
func (c Config) policyFor(p project, releaseTags []string) policy {
	var repos []selector
	exclude := slices.Clone(c.ExcludeRepositories)
	// The bills themselves are never a rule's matter.
	for _, b := range c.ReleaseBills {
		if name, repo, _ := strings.Cut(b, "/"); name == p.Name {
			exclude = append(exclude, repo)
		}
	}
	slices.Sort(exclude)
	// Several selectors of one rule apply one after the other: all must hold.
	for _, e := range slices.Compact(exclude) {
		repos = append(repos, selector{Kind: "doublestar", Decoration: "repoExcludes", Pattern: e})
	}
	if len(repos) == 0 {
		repos = []selector{{Kind: "doublestar", Decoration: "repoMatches", Pattern: "**"}}
	}

	var out policy
	out.Algorithm = "or"
	add := func(template, decoration, tags string, params map[string]any) {
		out.Rules = append(out.Rules, rule{
			ID: len(out.Rules) + 1, Priority: len(out.Rules) + 1,
			Action: "retain", Template: template, Params: params,
			TagSelectors:   []selector{{Kind: "doublestar", Decoration: decoration, Pattern: tags, Extras: untagged}},
			ScopeSelectors: map[string][]selector{"repository": repos},
		})
	}
	keep := append(slices.Clone(c.KeepTags), ownMark)
	slices.Sort(keep)
	add("always", "matches", tagPattern(slices.Compact(keep)), map[string]any{})
	if len(releaseTags) > 0 {
		add("always", "matches", tagPattern(releaseTags), map[string]any{})
	}
	add("nDaysSinceLastPull", "matches", "**", map[string]any{"nDaysSinceLastPull": c.PulledWithinDays})
	add("nDaysSinceLastPush", "matches", "**", map[string]any{"nDaysSinceLastPush": c.PushedWithinDays})
	// The newest are counted among the builds: signatures, attestations and
	// artifacts without a tag take no place (with "excludes" the extra leaves the
	// untagged out), and the first rule keeps all of those.
	add("latestPushedK", "excludes", signatures, map[string]any{"latestPushedK": c.NewestPerRepository})
	out.Trigger.Kind = "Schedule"
	out.Trigger.Settings = map[string]any{"cron": c.RetentionCron}
	out.Scope.Level = "project"
	out.Scope.Ref = p.ID
	return out
}

// normal is the part of a policy that decides what it does, as one string:
// without the ids, the order numbers and the times Harbor adds.
func (p policy) normal() (string, error) {
	p.ID = 0
	p.Rules = slices.Clone(p.Rules)
	for i := range p.Rules {
		p.Rules[i].ID, p.Rules[i].Priority = 0, 0
		if p.Rules[i].Params == nil {
			p.Rules[i].Params = map[string]any{}
		}
	}
	p.Trigger.Settings = map[string]any{"cron": p.Trigger.Settings["cron"]}
	b, err := json.Marshal(p)
	return string(b), err
}

func (r *run) ensureRetention(ctx context.Context, p project, releaseTags []string) error {
	want := r.cfg.policyFor(p, releaseTags)
	wanted, err := want.normal()
	if err != nil {
		return err
	}
	if p.Metadata.RetentionID != "" {
		have, same, err := r.retention(ctx, p, wanted)
		if err != nil {
			return err
		}
		if same {
			r.say("nothing to do: the retention rules of project %s are the declared ones; %s", p.Name, have)
			return nil
		}
		id, _ := strconv.ParseInt(p.Metadata.RetentionID, 10, 64)
		want.ID = id
		if _, err := r.api(ctx, "repair the retention rules of project "+p.Name, http.MethodPut, "/retentions/"+p.Metadata.RetentionID, want, nil, http.StatusOK); err != nil {
			return err
		}
		r.wrote(p)
	} else {
		if _, err := r.api(ctx, "create the retention rules of project "+p.Name, http.MethodPost, "/retentions", want, nil, http.StatusCreated); err != nil {
			return err
		}
		r.wrote(p)
		// The project's own record says which policy is now in force.
		if p, err = r.project(ctx, p.Name); err != nil {
			return err
		}
	}
	have, same, err := r.retention(ctx, p, wanted)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("the retention rules of project %s read back differ from the declared ones after they were written", p.Name)
	}
	r.say("the retention rules of project %s are written and read back: %d rules, %d release tags kept for good, schedule %q; %s",
		p.Name, len(want.Rules), len(releaseTags), r.cfg.RetentionCron, have)
	return nil
}

func (r *run) wrote(p project) {
	if r.written == nil {
		r.written = map[int64]bool{}
	}
	r.written[p.ID] = true
}

// retention reads a project's stored policy, says whether it is the wanted one
// and how its last run ended.
func (r *run) retention(ctx context.Context, p project, wanted string) (string, bool, error) {
	id := p.Metadata.RetentionID
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", false, fmt.Errorf("project %s has no valid retention id", p.Name)
	}
	var stored policy
	if _, err := r.api(ctx, "read the retention rules of project "+p.Name, http.MethodGet, "/retentions/"+id, nil, &stored, http.StatusOK); err != nil {
		return "", false, err
	}
	got, err := stored.normal()
	if err != nil {
		return "", false, err
	}
	var runs []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		Start  string `json:"start_time"`
	}
	if _, err := r.api(ctx, "read the retention runs of project "+p.Name, http.MethodGet, "/retentions/"+id+"/executions?page=1&page_size=100", nil, &runs, http.StatusOK); err != nil {
		return "", false, err
	}
	last := "it has not run yet"
	newest := int64(0)
	for _, e := range runs {
		if e.ID > newest {
			newest, last = e.ID, fmt.Sprintf("its last run of %s has the status %s", e.Start, e.Status)
		}
	}
	return last, got == wanted, nil
}

type collection struct {
	Type, Cron     string
	DeleteUntagged bool
	DryRun         bool
	Workers        int
}

// collection reads the stored schedule. job_parameters may carry the address of
// Harbor's queue with a login in it: only the three known fields are decoded and
// the text itself is never logged.
func (r *run) collection(ctx context.Context) (collection, error) {
	const what = "read the garbage collection schedule"
	var c collection
	var in struct {
		Schedule *struct {
			Type string `json:"type"`
			Cron string `json:"cron"`
		} `json:"schedule"`
		Parameters string `json:"job_parameters"`
	}
	if _, err := r.api(ctx, what, http.MethodGet, "/system/gc/schedule", nil, &in, http.StatusOK); err != nil {
		return c, err
	}
	if in.Schedule != nil {
		c.Type, c.Cron = in.Schedule.Type, in.Schedule.Cron
	}
	if in.Parameters != "" {
		var p struct {
			DeleteUntagged bool `json:"delete_untagged"`
			DryRun         bool `json:"dry_run"`
			Workers        int  `json:"workers"`
		}
		if json.Unmarshal([]byte(in.Parameters), &p) != nil {
			return c, errors.New(what + ": its parameters are not readable")
		}
		c.DeleteUntagged, c.DryRun, c.Workers = p.DeleteUntagged, p.DryRun, p.Workers
	}
	return c, nil
}

// ensureCollection keeps the schedule of the garbage collection. It never asks
// for untagged artifacts to be deleted: that would act on every project, the
// caches included. It never sends the type Manual, which starts a run at once.
func (r *run) ensureCollection(ctx context.Context) error {
	want := r.cfg.Collection.stored()
	have, err := r.collection(ctx)
	if err != nil {
		return err
	}
	changed := have != want
	if changed {
		method, ok := http.MethodPut, http.StatusOK
		if have.Type == "" || have.Type == "None" {
			method, ok = http.MethodPost, http.StatusCreated
		}
		body := map[string]any{
			"schedule":   map[string]any{"type": want.Type, "cron": want.Cron},
			"parameters": map[string]any{"delete_untagged": false, "dry_run": false, "workers": want.Workers},
		}
		if _, err := r.api(ctx, "write the garbage collection schedule", method, "/system/gc/schedule", body, nil, ok); err != nil {
			return err
		}
		if have, err = r.collection(ctx); err != nil {
			return err
		}
		if have != want {
			return fmt.Errorf("the garbage collection schedule read back (%s %q) differs from the declared one after it was written", have.Type, have.Cron)
		}
	}
	var runs []struct {
		Status  string `json:"job_status"`
		Created string `json:"creation_time"`
	}
	if _, err := r.api(ctx, "read the garbage collection runs", http.MethodGet, "/system/gc?page=1&page_size=1&sort=-creation_time", nil, &runs, http.StatusOK); err != nil {
		return err
	}
	last := "it has not run yet"
	if len(runs) > 0 {
		last = fmt.Sprintf("its last run of %s has the status %s", runs[0].Created, runs[0].Status)
	}
	if changed {
		r.say("the garbage collection schedule %q is written and read back; %s", want.Cron, last)
	} else {
		r.say("nothing to do: the garbage collection schedule is the declared one; %s", last)
	}
	return nil
}

// stored is the declared schedule in the form that Harbor gives back.
func (c Collection) stored() collection {
	return collection{Type: "Custom", Cron: c.Cron, Workers: c.Workers}
}

// withdrawCollection removes the schedule of the garbage collection when the
// declared state had it enabled and the stored one is still the declared one.
// Another schedule is somebody else's. Removing it starts no collection.
func (r *run) withdrawCollection(ctx context.Context) error {
	if !r.cfg.Collection.Enabled {
		return nil
	}
	have, err := r.collection(ctx)
	if err != nil {
		return err
	}
	if have != r.cfg.Collection.stored() {
		r.say("nothing to do: the garbage collection schedule is not the one this command set (%s %q)", have.Type, have.Cron)
		return nil
	}
	body := map[string]any{"schedule": map[string]any{"type": "None"}, "parameters": map[string]any{}}
	if _, err := r.api(ctx, "remove the garbage collection schedule", http.MethodPut, "/system/gc/schedule", body, nil, http.StatusOK); err != nil {
		return err
	}
	if have, err = r.collection(ctx); err != nil {
		return err
	}
	if have.Type != "" && have.Type != "None" {
		return fmt.Errorf("the garbage collection schedule %q is still there after it was removed", have.Cron)
	}
	r.say("the garbage collection schedule is removed and read back as gone")
	return nil
}

// api calls Harbor's API as the admin.
func (r *run) api(ctx context.Context, what, method, path string, in, out any, ok ...int) (int, error) {
	return r.json(ctx, what, method, r.core+"/api/v2.0"+path, in, out, ok...)
}

// json sends in and decodes the answer into out; an empty answer and a 404
// leave out as it is. An error names the status, never a body.
func (r *run) json(ctx context.Context, what, method, target string, in, out any, ok ...int) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", what, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	req.SetBasicAuth("admin", r.admin)
	req.Header.Set("X-Is-Resource-Name", "true")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, b, err := r.do(req, what, ok...)
	if err != nil || out == nil || status == http.StatusNotFound || len(bytes.TrimSpace(b)) == 0 {
		return status, err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return status, fmt.Errorf("%s: the answer is not the expected JSON", what)
	}
	return status, nil
}

// pull reads one object of the registry's own protocol.
func (r *run) pull(ctx context.Context, what, login, path, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.core+path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	req.Header.Set("Authorization", "Bearer "+login)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	_, b, err := r.do(req, what, http.StatusOK)
	return b, err
}

func (r *run) do(req *http.Request, what string, ok ...int) (int, []byte, error) {
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !slices.Contains(ok, resp.StatusCode) {
		return resp.StatusCode, nil, fmt.Errorf("%s: the answer is status %d", what, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s: %w", what, err)
	}
	if len(b) > maxBody {
		return resp.StatusCode, nil, fmt.Errorf("%s: the answer is larger than %d bytes", what, maxBody)
	}
	return resp.StatusCode, b, nil
}
