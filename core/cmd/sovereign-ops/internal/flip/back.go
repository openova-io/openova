package flip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"sigs.k8s.io/yaml"
)

// beforeKey is the annotation in which the flip keeps, in the file it moves,
// what that file said before. The way back restores exactly that: a value
// derived a second time could name another registry than the region came from.
const beforeKey = "catalyst.openova.io/before-upstream-flip"

// errNoRecord: the file was flipped by a program that kept no record.
var errNoRecord = errors.New("was flipped before the flip kept a record of what the file said, so what to go back to is unknown")

// record is the content of beforeKey. Fields holds every field the flip can
// change that was there; one that is missing here did not exist. Tag is the
// tag the flip left in the catalog.
type record struct {
	Fields map[string]interface{} `json:"fields"`
	Tag    string                 `json:"tag,omitempty"`
}

var (
	documentFields = []string{keyConsume, keyHost, keyScheme}
	catalogFields  = []string{"url", "secretRef", "insecure", "ref"}
)

// snapshot is a copy of the named fields of m, untouched by a later change.
func snapshot(m map[string]interface{}, fields []string) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	copied := map[string]interface{}{}
	return copied, json.Unmarshal(b, &copied)
}

// keep writes the record into the annotations that annotate has made.
func keep(meta map[string]interface{}, r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	meta["annotations"].(map[string]interface{})[beforeKey] = string(b)
	return nil
}

// restore puts the recorded fields of the object b back and takes the record
// out. where is "data" or "spec". It reports false for a file that is not
// flipped, as flipped judges it.
func restore(b []byte, kind, name, where string, fields []string, changeID string, flipped func(map[string]interface{}) bool) ([]byte, bool, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(b, &o); err != nil {
		return nil, false, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := o["metadata"].(map[string]interface{})
	body, _ := o[where].(map[string]interface{})
	if o["kind"] != kind || meta == nil || meta["name"] != name || body == nil {
		return nil, false, fmt.Errorf("not the %s %s with a %s", kind, name, where)
	}
	if !flipped(body) {
		return nil, false, nil
	}
	annotations, _ := meta["annotations"].(map[string]interface{})
	kept, _ := annotations[beforeKey].(string)
	if kept == "" {
		return nil, false, errNoRecord
	}
	var r record
	if err := json.Unmarshal([]byte(kept), &r); err != nil || len(r.Fields) == 0 {
		return nil, false, fmt.Errorf("the record in %s cannot be read", beforeKey)
	}
	if ref, _ := body["ref"].(map[string]interface{}); r.Tag != "" && ref["tag"] != r.Tag {
		return nil, false, fmt.Errorf("names the release %v and the flip left %s: the release moved since, so the source before the flip no longer fits", ref["tag"], r.Tag)
	}
	for _, f := range fields {
		if v, ok := r.Fields[f]; ok {
			body[f] = v
		} else {
			delete(body, f)
		}
	}
	annotate(meta, changeID)
	delete(annotations, beforeKey)
	out, err := yaml.Marshal(o)
	return out, err == nil, err
}

// Back takes the flip of every region back in one commit. It reads every file
// of every region first: one that cannot go back refuses the whole step, so
// a pair is never left with one region at each registry.
func Back(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, fqdn string) ([]string, Plan, error) {
	p := Plan{ChangeID: gitwrite.NewChangeID()}
	regions, err := gitwrite.Regions(ctx, w, repo, fqdn)
	if err != nil {
		return nil, p, gitError("list the regions of "+fqdn, err)
	}
	if len(regions) == 0 {
		return nil, p, fmt.Errorf("clusters/%s/regions holds no region folder; seed-repo has not run", fqdn)
	}
	scope := gitwrite.RegionPlatform(fqdn, []string{"root"}, regions)
	ch := gitwrite.Change{Scope: scope, Repo: repo, Summary: "upstream-flip: every region consumes the registry it came from",
		ChangeID: p.ChangeID, Via: gitwrite.ViaController}
	var evidence []string
	originSet, localSet := map[string]bool{}, map[string]bool{}
	for _, region := range regions {
		root := "clusters/" + fqdn + "/regions/" + region + "/platform/root/"
		b, sha, err := w.Read(ctx, scope, repo, root+variables)
		if err != nil {
			return nil, p, gitError("read "+root+variables, err)
		}
		var vars struct {
			Data map[string]string `json:"data"`
		}
		if err := yaml.Unmarshal(b, &vars); err != nil {
			return nil, p, fmt.Errorf("%s: not YAML: %w", root+variables, err)
		}
		local := vars.Data[keyLocal]
		if local == "" {
			return nil, p, fmt.Errorf("%s: has no value %s", root+variables, keyLocal)
		}
		localSet[local] = true
		if origin := vars.Data[keyOrigin]; origin != "" {
			originSet[origin] = true
		}
		out, changed, err := restore(b, "ConfigMap", "sovereign-variables", "data", documentFields, p.ChangeID,
			func(d map[string]interface{}) bool { return d[keyConsume] == consumeLocal })
		if err != nil {
			return nil, p, fmt.Errorf("%s: %w", root+variables, err)
		}
		if changed {
			ch.Files = append(ch.Files, gitwrite.FileChange{Path: root + variables, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
		} else {
			evidence = append(evidence, "not flipped: "+root+variables)
		}
		cat, catSHA, err := w.Read(ctx, scope, repo, root+catalog)
		if errors.Is(err, gitwrite.ErrNotFound) {
			evidence = append(evidence, "not in Git, so not moved: "+root+catalog)
			continue
		}
		if err != nil {
			return nil, p, gitError("read "+root+catalog, err)
		}
		out, changed, err = restore(cat, "OCIRepository", "catalog", "spec", catalogFields, p.ChangeID,
			func(s map[string]interface{}) bool { url, _ := s["url"].(string); return host(url) == local })
		if err != nil {
			return nil, p, fmt.Errorf("%s: %w", root+catalog, err)
		}
		if changed {
			ch.Files = append(ch.Files, gitwrite.FileChange{Path: root + catalog, Op: gitwrite.OpUpsert, Content: out, IfMatch: catSHA})
		} else {
			evidence = append(evidence, "not flipped: "+root+catalog)
		}
	}
	p.Origins, p.Locals = sorted(originSet), sorted(localSet)
	if len(ch.Files) == 0 {
		return evidence, p, nil
	}
	res, err := w.Commit(ctx, ch)
	if err != nil {
		return nil, p, gitError("commit the way back", err)
	}
	evidence = append(evidence, "commit "+res.Commit)
	for _, f := range ch.Files {
		evidence = append(evidence, "taken back "+f.Path)
	}
	return evidence, p, nil
}

// runBack commits the way back, then waits until no source of the kit names a
// region's own registry and every one is ready again, in every region.
func runBack(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, fqdn string, targets []Target, deadline time.Time, interval time.Duration) ([]string, error) {
	// A cluster that does not answer stops the step before the commit.
	for _, t := range targets {
		if _, err := runningRelease(ctx, t.Cluster); err != nil {
			return nil, fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	regions, err := gitwrite.Regions(ctx, w, repo, fqdn)
	if err != nil {
		return nil, gitError("list the regions of "+fqdn, err)
	}
	if len(regions) > len(targets) {
		return nil, fmt.Errorf("the Git repository names %d regions and the clusters of %d can be read: nothing is taken back while a region cannot be read", len(regions), len(targets))
	}
	evidence, p, err := Back(ctx, w, repo, fqdn)
	if err != nil {
		return evidence, err
	}
	kit := make([]Target, len(targets))
	for i, t := range targets {
		kit[i] = Target{Name: t.Name, Cluster: kitSources{t.Cluster}}
	}
	waited, err := Await(ctx, kit, p.Locals, time.Until(deadline), interval)
	evidence = append(evidence, waited...)
	if err != nil {
		return evidence, err
	}
	pulled, err := AwaitCharts(ctx, kit, p.Origins, p.ChangeID, deadline, interval)
	return append(evidence, pulled...), err
}

// kitSources lists only what the kit places: objects of flux-system and those
// without a namespace. An Organization's own source may name the region's
// registry before and after the flip and never holds the way back.
type kitSources struct{ Cluster }

func (k kitSources) List(ctx context.Context, apiVersion, resource string) ([]map[string]interface{}, error) {
	all, err := k.Cluster.List(ctx, apiVersion, resource)
	var out []map[string]interface{}
	for _, o := range all {
		meta, _ := o["metadata"].(map[string]interface{})
		if ns, _ := meta["namespace"].(string); ns == "" || ns == "flux-system" {
			out = append(out, o)
		}
	}
	return out, err
}
