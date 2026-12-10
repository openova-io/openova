package orgintake

// The WordPress the earlier pipeline installed.
//
// Before CTL-207 the provisioning service installed an Organization's
// WordPress as plain files of the Organization's repository (TenantRepo),
// not as an Application:
//
//	vcluster/apps/app-wordpress.yaml                  the workload
//	vcluster/apps/db-mysql.yaml                       its database, shared by every MySQL app of the Organization
//	vcluster/apps/kustomization.yaml                  the index that lists both
//	vcluster/host-apps/app-wordpress-hostroute.yaml   the host route
//	vcluster/host-apps/kustomization.yaml             the index that lists it
//
// An Organization still holding those files RUNS WordPress, and the day-2
// route answers so:
//
//	list     the Organization's Applications show "wordpress" once (handler.HandleOrgApplications)
//	remove   the files and their index entries are deleted in one commit, 202
//	install  409 LegacyInstallRefusal, nothing is committed: never a second WordPress
//
// "absent" is answered only when neither these files nor the Application's
// own file are there.
//
// WordPress is the one product recognised here. The earlier pipeline wrote
// other products too, and they are NOT recognised, so the route reads them
// "absent": openclaw, stalwart-mail, newapi and agenity as host files
// vcluster/host-apps/app-<product>.yaml (a different shape: no host route, no
// database file; an install of one of them makes a second copy), and the
// catalogue products with no Application on this Sovereign as
// vcluster/apps/app-<product>.yaml (the route neither installs nor removes
// them). The found file of CTL-207 records both.

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// LegacyProduct is the one product of the earlier pipeline the route
// recognises (see above for the ones it does not).
const LegacyProduct = "wordpress"

// LegacyInstallRefusal is the answer to an install of LegacyProduct on an
// Organization that holds the earlier pipeline's files.
const LegacyInstallRefusal = "this Organization already runs WordPress installed by the earlier pipeline; remove it first"

const (
	legacyAppsDir     = "vcluster/apps"
	legacyHostAppsDir = "vcluster/host-apps"
	legacyApp         = legacyAppsDir + "/app-wordpress.yaml"
	legacyDB          = legacyAppsDir + "/db-mysql.yaml"
	legacyAppsIndex   = legacyAppsDir + "/kustomization.yaml"
	legacyRoute       = legacyHostAppsDir + "/app-wordpress-hostroute.yaml"
	legacyRouteIndex  = legacyHostAppsDir + "/kustomization.yaml"
)

// legacyScope is the scope of the removal: the Organization's own robot, as
// for its intent, and only the two folders of the earlier pipeline.
func legacyScope(org string) gitwrite.Scope {
	return gitwrite.Scope{Name: "org-legacy", Robot: gitwrite.OrgIntent(org).Robot,
		Prefixes: []string{legacyAppsDir + "/", legacyHostAppsDir + "/"}}
}

// legacyFile is one file of the earlier pipeline as the repository holds it.
type legacyFile struct {
	content []byte
	sha     string // "" when the file is not there
}

// legacyState is the earlier pipeline's WordPress of one Organization.
type legacyState map[string]legacyFile

// readLegacy reads the five files of the earlier pipeline of org. A file
// that is not there is an empty legacyFile; any other read error is returned.
func readLegacy(ctx context.Context, d intent.Deps, org string) (legacyState, error) {
	st := legacyState{}
	for _, p := range []string{legacyApp, legacyDB, legacyAppsIndex, legacyRoute, legacyRouteIndex} {
		content, sha, err := d.Git.Read(ctx, legacyScope(org), intent.TenantRepo(org), p)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			return nil, err
		}
		st[p] = legacyFile{content, sha}
	}
	return st, nil
}

// installed: the workload, its host route, or an index entry of either is there.
func (st legacyState) installed() bool {
	return st[legacyApp].sha != "" || st[legacyRoute].sha != "" ||
		listed(st[legacyAppsIndex].content, path.Base(legacyApp)) || listed(st[legacyRouteIndex].content, path.Base(legacyRoute))
}

// LegacyWordPress reports whether Organization org runs the WordPress the
// earlier pipeline installed.
func LegacyWordPress(ctx context.Context, d intent.Deps, org string) (bool, error) {
	st, err := readLegacy(ctx, d, org)
	if err != nil {
		return false, err
	}
	return st.installed(), nil
}

// removeLegacy deletes the earlier pipeline's WordPress of org in one
// commit: the workload, the host route, their index entries, and the
// database unless the index still lists another app, which may use it. Each
// file carries the blob SHA it was read with, so a concurrent change fails
// the commit instead of being overwritten. present is false when there is
// nothing to remove.
func removeLegacy(ctx context.Context, d intent.Deps, org string) (present bool, out intent.Outcome, err error) {
	st, err := readLegacy(ctx, d, org)
	if err != nil || !st.installed() {
		return false, intent.Outcome{}, err
	}
	gone := []string{legacyApp, legacyRoute}
	if !othersListed(st[legacyAppsIndex].content, path.Base(legacyApp)) {
		gone = append(gone, legacyDB)
	}
	out = intent.Outcome{ChangeID: gitwrite.NewChangeID(), State: intent.StateCommitted}
	change := gitwrite.Change{Scope: legacyScope(org), Repo: intent.TenantRepo(org), Summary: "Remove the WordPress of the earlier pipeline",
		ChangeID: out.ChangeID, Via: gitwrite.ViaEvent}
	add := func(p string, op gitwrite.Op, content []byte) {
		change.Files = append(change.Files, gitwrite.FileChange{Path: p, Op: op, Content: content, IfMatch: st[p].sha})
		out.Targets = append(out.Targets, intent.Target{Namespace: org, Name: path.Base(p), Path: p, Op: op})
	}
	for _, p := range gone {
		if st[p].sha != "" {
			add(p, gitwrite.OpDelete, nil)
		}
	}
	for _, index := range []string{legacyAppsIndex, legacyRouteIndex} {
		if f := st[index]; f.sha != "" {
			if kept := unlist(f.content, gone); string(kept) != string(f.content) {
				add(index, gitwrite.OpUpsert, kept)
			}
		}
	}
	res, err := d.Git.Commit(ctx, change)
	if err != nil {
		return true, intent.Outcome{}, err
	}
	out.Commit, out.Noop = res.Commit, !res.Committed
	return true, out, nil
}

// listed: the index lists the file name.
func listed(index []byte, name string) bool {
	for _, line := range strings.Split(string(index), "\n") {
		if strings.TrimSpace(line) == "- "+name {
			return true
		}
	}
	return false
}

// othersListed: the index lists an app-*.yaml other than name.
func othersListed(index []byte, name string) bool {
	for _, line := range strings.Split(string(index), "\n") {
		entry := strings.TrimPrefix(strings.TrimSpace(line), "- ")
		if entry != strings.TrimSpace(line) && entry != name && strings.HasPrefix(entry, "app-") && strings.HasSuffix(entry, ".yaml") {
			return true
		}
	}
	return false
}

// unlist is the index without the entries of the paths gone; every other
// line is kept as it is.
func unlist(index []byte, gone []string) []byte {
	drop := map[string]bool{}
	for _, p := range gone {
		drop["- "+path.Base(p)] = true
	}
	lines := strings.Split(string(index), "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !drop[strings.TrimSpace(line)] {
			kept = append(kept, line)
		}
	}
	return []byte(strings.Join(kept, "\n"))
}
