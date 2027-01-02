package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tools/guards/internal/publishedcharts"
)

// hashAnnotation is the Chart.yaml annotation a chart version is published with: the content hash
// of the cut that published it, so that a cut run again finds the version and publishes nothing.
const hashAnnotation = "openova.io/content-hash"

var (
	hashLine     = regexp.MustCompile(`(?m)^[ \t]+["']?openova\.io/content-hash["']?:[ \t]*["']?([0-9a-f]{64})`)
	digestLine   = regexp.MustCompile(`(?m)^Digest:[ \t]*(sha256:[0-9a-f]{64})[ \t]*$`)
	semverTag    = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	dependencies = regexp.MustCompile(`(?m)^dependencies:[ \t]*(#.*)?\n(?:[ \t]*(?:#.*)?\n)*[ \t]*- `)
	annotations  = regexp.MustCompile(`(?m)^annotations:(.*)$`)
)

// runner starts a program in dir and returns what it printed, standard output and error together.
type runner func(dir, name string, args ...string) (string, error)

// execRunner starts the program; on a failure the error holds the end of what it printed.
func execRunner() runner {
	return func(dir, name string, args ...string) (string, error) {
		cmd := command(dir, name, args...)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			text := strings.TrimSpace(out.String())
			if len(text) > 2000 {
				text = "..." + text[len(text)-2000:]
			}
			return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, text)
		}
		return out.String(), nil
	}
}

// ociRegistry publishes a chart to an OCI registry on ghcr.io as the per-merge release did: the
// dependencies built, `helm package`, `helm push`, then signed and attested with cosign (keyless
// when the job holds an OIDC token, with the release key when one is named).
type ociRegistry struct {
	repo    string // oci://ghcr.io/<org>
	org     string
	signKey string // a cosign key reference (env://RELEASE_KEY); "" when the release key is absent
	keyless bool   // the job holds an OIDC token for keyless signing
	syft    string // the syft program the SBOM is made with
	tmp     string // where the packages and SBOMs are written
	run     runner
	log     io.Writer // where a wait for the registry is said; nil says nothing
}

// newOCIRegistry checks the registry's name and the way a cut signs. A dry cut (dry) only reads the
// registry, its versions and the hash of the top one; batch wraps it in dryRegistry, which says what
// it would publish and sign and does neither, so it takes no key and no OIDC token: a dry cut that
// demanded either refused before its first read (#11208).
func newOCIRegistry(repo, signKey string, keyless, dry bool, syft, tmp string, run runner) (ociRegistry, error) {
	host, org, ok := strings.Cut(strings.TrimPrefix(repo, "oci://"), "/")
	if !strings.HasPrefix(repo, "oci://") || !ok || host != "ghcr.io" || org == "" || strings.Contains(org, "/") {
		return ociRegistry{}, fmt.Errorf("the registry %q is not oci://ghcr.io/<org>: the versions are listed through the GitHub packages API", repo)
	}
	if dry {
		return ociRegistry{repo: repo, org: org, syft: syft, tmp: tmp, run: run}, nil
	}
	if signKey == "" && !keyless {
		return ociRegistry{}, errors.New("no way to sign: neither a release key nor an OIDC token (ACTIONS_ID_TOKEN_REQUEST_URL)")
	}
	return ociRegistry{repo: repo, org: org, signKey: signKey, keyless: keyless, syft: syft, tmp: tmp, run: run}, nil
}

// chartName is the name: of <worktree>/<dir>/Chart.yaml.
func chartName(worktree, dir string) (string, error) {
	text, err := os.ReadFile(filepath.Clean(filepath.Join(worktree, dir, "Chart.yaml")))
	if err != nil {
		return "", err
	}
	m := publishedcharts.NameLine.FindSubmatch(text)
	if m == nil {
		return "", refuse("%s/Chart.yaml has no top-level name: line", dir)
	}
	return string(m[1]), nil
}

// probeChart is the project's scratch repository on the registry: the start check of a cut writes
// one version to it and deletes it again. It is no Blueprint; nothing installs it.
const probeChart = "release-cut-probe"

// probeNow is the moment the probe's version is named after (a test sets it).
var probeNow = time.Now

// probeTag is the tag of a version the start check writes: 0.0.0-probe.<the Unix second it is made>.
var probeTag = regexp.MustCompile(`^0\.0\.0-probe\.([0-9]+)$`)

// versionID is the id the packages API gives a version of a package; it deletes a version by it.
var versionID = regexp.MustCompile(`^[0-9]+$`)

var errNoVersionIDs = errors.New("the list of its versions has no version ids to delete by")

// Check proves that the login the cut publishes with may WRITE to the registry, with the smallest
// real write it takes: a chart of one Chart.yaml, packaged and pushed to the scratch repository
// <repo>/release-cut-probe at a version of this moment, then deleted again (the version, or the
// package when no other version is left in it: GitHub refuses to delete a package's last version).
// A token that may only read refuses the push, and the cut is refused before it writes.
//
// The probe is deleted wherever the packages API gives the versions' ids. The repository's own
// runner answers that list from the registry's tags, which have no id, and its token may not delete
// a package: there the probe stays, and the note says so. The delete is deferred, so it runs on
// every path once the push is tried, also when the push reports a failure (a push can store the
// version and fail after it, on a timeout of the reply). A probe an earlier check left (a cut
// stopped between its push and its delete, or a delete the API refused) is deleted by the next
// check that has the ids: each check deletes every probe version older than its own with its own. A
// delete that fails is a note to print, not a refusal: the write was proven.
func (r ociRegistry) Check() (note string, err error) {
	dir, err := os.MkdirTemp(r.tmp, "probe-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	stamp := probeNow().Unix()
	version := "0.0.0-probe." + strconv.FormatInt(stamp, 10)
	if err := os.MkdirAll(filepath.Join(dir, probeChart), 0o750); err != nil {
		return "", err
	}
	chart := "apiVersion: v2\nname: " + probeChart + "\nversion: " + version +
		"\ndescription: the start check of a release cut writes this version and deletes it again\n"
	if err := os.WriteFile(filepath.Join(dir, probeChart, "Chart.yaml"), []byte(chart), 0o600); err != nil {
		return "", err
	}
	if _, err := r.run(dir, "helm", "package", probeChart, "--destination", dir); err != nil {
		return "", err
	}
	defer func() {
		found, derr := r.deleteProbes(stamp)
		switch {
		case err != nil:
			// The push failed: what it may have stored is deleted when the API lets it; the
			// refusal is the push's.
		case errors.Is(derr, errNoVersionIDs):
			note = fmt.Sprintf("the start check wrote %s/%s:%s and it stays there: %v; nothing installs it", r.repo, probeChart, version, derr)
		case derr != nil:
			note = fmt.Sprintf("the start check wrote %s/%s:%s and could not delete it (%v); the next start check deletes it", r.repo, probeChart, version, derr)
		case !found:
			note = fmt.Sprintf("the start check wrote %s/%s:%s and the packages API does not list it; the next start check deletes it", r.repo, probeChart, version)
		}
	}()
	if _, _, err := r.push("", filepath.Join(dir, probeChart+"-"+version+".tgz"), probeChart, version, ""); err != nil {
		return "", fmt.Errorf("the push of %s/%s:%s: %v", r.repo, probeChart, version, err)
	}
	return "", nil
}

// deleteProbes deletes, through the GitHub packages API, every version of the scratch repository a
// start check wrote at the second stamp or before (this check's own and any an earlier check left);
// the package itself when no other version is in it (the API refuses to delete a package's last
// version). A probe of a later second is another check's, running now, and is left to it. found is
// whether this check's own version is listed; a package the API does not know holds nothing. A list
// that names a probe without the id of its version is errNoVersionIDs, and no delete is asked for.
func (r ociRegistry) deleteProbes(stamp int64) (found bool, err error) {
	pkg := "/orgs/" + r.org + "/packages/container/" + probeChart
	out, err := r.run("", "gh", "api", pkg+"/versions", "--paginate", "--jq", `.[] | "\(.id) \(.metadata.container.tags | join(","))"`)
	if err != nil {
		if strings.Contains(out, "HTTP 404") {
			return false, nil
		}
		return false, err
	}
	var ids []string
	n := 0
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		n++
		if len(f) != 2 {
			continue // an untagged version: no probe's
		}
		for _, tag := range strings.Split(f[1], ",") {
			m := probeTag.FindStringSubmatch(tag)
			if m == nil {
				continue
			}
			if at, perr := strconv.ParseInt(m[1], 10, 64); perr == nil && at <= stamp {
				if !versionID.MatchString(f[0]) {
					return false, errNoVersionIDs
				}
				found = found || at == stamp
				ids = append(ids, f[0])
				break
			}
		}
	}
	if len(ids) == 0 {
		return found, nil
	}
	if len(ids) == n {
		_, err = r.run("", "gh", "api", "--method", "DELETE", pkg)
		return found, err
	}
	for _, id := range ids {
		if _, derr := r.run("", "gh", "api", "--method", "DELETE", pkg+"/versions/"+id); derr != nil && err == nil {
			err = derr
		}
	}
	return found, err
}

// tags are the tags of the chart's package, none when it was never published.
func (r ociRegistry) tags(name string) ([]string, error) {
	out, err := r.run("", "gh", "api", "/orgs/"+r.org+"/packages/container/"+name+"/versions",
		"--paginate", "--jq", ".[].metadata.container.tags[]?")
	if err != nil {
		if strings.Contains(out, "HTTP 404") {
			return nil, nil // never published
		}
		return nil, err
	}
	return strings.Fields(out), nil
}

// Holds reads the version as an installation pulls it. The registry says "not found" for a version
// of a package it has; for a package it has never held it may refuse the login instead, and then
// the list of the package's tags tells the two apart. Any other failure is an error, never "absent".
//
// A version a cut published (it carries the content hash) is unsigned while the signature or the
// attestation of its digest is not among the package's tags: the cut stopped between its push and
// them. A version without the hash is none of a cut's: the cut does not vouch for it.
func (r ociRegistry) Holds(name, version string) (held, error) {
	out, err := r.run("", "helm", "show", "chart", r.repo+"/"+name, "--version", version)
	if err == nil {
		h := held{there: true}
		digest := digestLine.FindStringSubmatch(out)
		if digest != nil {
			h.digest = digest[1]
		}
		m := hashLine.FindStringSubmatch(out)
		if m == nil {
			return h, nil
		}
		h.hash = m[1]
		if digest == nil {
			return held{}, fmt.Errorf("helm show chart %s %s printed no digest, so whether it is signed cannot be read", name, version)
		}
		tags, err := r.tags(name)
		if err != nil {
			return held{}, err
		}
		sig, att := signedTags(digest[1])
		h.unsigned = !contains(tags, sig) || !contains(tags, att)
		return h, nil
	}
	if strings.Contains(out, "/"+name+":"+version+": not found") {
		return held{}, nil
	}
	if tags, terr := r.tags(name); terr == nil && len(tags) == 0 {
		return held{}, nil
	}
	return held{}, err
}

// notAChart is what helm says of a tag that holds something else than a chart, a container image
// pushed under the chart's name for example.
const notAChart = "manifest does not contain minimum number of descriptors"

// List is every version tag of the chart; the highest carries the content hash it was published
// with (the only one a cut can use again: a cut publishes above every version listed). The tags are
// read from the highest down to the first that is a chart: one above it that is no chart is no
// version of the chart and is left out. A tag below it is not read.
func (r ociRegistry) List(worktree, dir string) ([]published, error) {
	name, err := chartName(worktree, dir)
	if err != nil {
		return nil, err
	}
	tags, err := r.tags(name)
	if err != nil {
		return nil, err
	}
	var list []published
	for _, tag := range tags {
		if !semverTag.MatchString(tag) {
			continue // a signature or attestation tag
		}
		list = append(list, published{Version: tag})
	}
	for len(list) > 0 {
		top := 0
		for i := range list {
			if compareSemver(list[i].Version, list[top].Version) > 0 {
				top = i
			}
		}
		show, err := r.run("", "helm", "show", "chart", r.repo+"/"+name, "--version", list[top].Version)
		if err == nil {
			if m := hashLine.FindStringSubmatch(show); m != nil {
				list[top].Hash = m[1]
			}
			break
		}
		if !strings.Contains(show, notAChart) {
			return nil, err
		}
		if r.log != nil {
			say(r.log, "batch: %s %s in the registry is no chart; it is left out of the chart's versions\n", name, list[top].Version)
		}
		list = append(list[:top], list[top+1:]...)
	}
	return list, nil
}

// annotate is the Chart.yaml with the content-hash annotation, any earlier one replaced.
func annotate(text []byte, hash string) ([]byte, error) {
	lines := strings.SplitAfter(string(text), "\n")
	var kept []string
	for _, l := range lines {
		if !hashLine.MatchString(strings.TrimRight(l, "\n")) {
			kept = append(kept, l)
		}
	}
	body := strings.Join(kept, "")
	entry := "openova.io/content-hash: \"" + hash + "\"\n"
	m := annotations.FindStringSubmatchIndex(body)
	if m == nil {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		return []byte(body + "annotations:\n  " + entry), nil
	}
	if rest := strings.TrimSpace(body[m[2]:m[3]]); rest != "" && !strings.HasPrefix(rest, "#") {
		return nil, refuse("Chart.yaml: the annotations are written inline (%s); the cut adds %s only to a block", rest, hashAnnotation)
	}
	indent := "  "
	after := body[m[1]:]
	for _, l := range strings.Split(strings.TrimPrefix(after, "\n"), "\n") {
		t := strings.TrimLeft(l, " ")
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if n := len(l) - len(t); n > 0 {
			indent = l[:n]
		}
		break
	}
	return []byte(body[:m[1]] + "\n" + indent + strings.TrimSuffix(entry, "\n") + after), nil
}

// keepTracked holds the bytes of the tracked files `helm dependency build` may rewrite (the
// vendored charts and Chart.lock) and gives them back.
func keepTracked(worktree, dir string) (func() error, error) {
	out, err := gitRepo{worktree}.run("ls-files", "-z", "--", dir+"/charts", dir+"/Chart.lock")
	if err != nil {
		return nil, err
	}
	kept := map[string][]byte{}
	for _, f := range strings.Split(out, "\x00") {
		if f == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Clean(filepath.Join(worktree, f)))
		if err != nil {
			return nil, err
		}
		kept[f] = b
	}
	return func() error {
		for f, b := range kept {
			if err := os.WriteFile(filepath.Join(worktree, f), b, 0o600); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// Publish packages the chart folder of the checkout with the content-hash annotation, pushes it,
// signs it and attests its SBOM. The checkout is left as it was. Right before the push the registry
// is read for that very version: one it holds with this content is signed and not pushed again, and
// one it holds with any other content refuses the cut (a push would replace it under its tag).
func (r ociRegistry) Publish(worktree, dir, version, hash string) (err error) {
	file := filepath.Join(worktree, dir, "Chart.yaml")
	orig, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return err
	}
	name := publishedcharts.NameLine.FindSubmatch(orig)
	if name == nil {
		return refuse("%s/Chart.yaml has no top-level name: line", dir)
	}
	annotated, err := annotate(orig, hash)
	if err != nil {
		return err
	}
	restore, err := keepTracked(worktree, dir)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := restore(); err == nil {
			err = rerr
		}
		if werr := os.WriteFile(file, orig, 0o600); err == nil {
			err = werr
		}
	}()
	if err := os.WriteFile(file, annotated, 0o600); err != nil {
		return err
	}
	if dependencies.Match(orig) {
		// scripts/helm-dep.sh is the one entry point of a dependency build (the guard
		// helm-dep-direct): it retries a download that failed.
		if _, err := r.run(worktree, "bash", "-c", `. scripts/lib/helm-dep-repos.sh && add_dep_repos "$1" && sh scripts/helm-dep.sh build "$1"`, "release-cut", dir); err != nil {
			return err
		}
	}
	if _, err := r.run(worktree, "helm", "package", dir, "--destination", r.tmp); err != nil {
		return err
	}
	tgz := filepath.Join(r.tmp, string(name[1])+"-"+version+".tgz")
	if _, err := os.Stat(tgz); err != nil {
		return fmt.Errorf("helm package wrote no %s: %w", tgz, err)
	}
	h, err := r.Holds(string(name[1]), version)
	if err != nil {
		return fmt.Errorf("whether the registry holds %s %s could not be read before its push: %w", name[1], version, err)
	}
	if h.there {
		if h.hash != hash {
			return heldTwice(string(name[1]), version, h.hash, hash)
		}
		return r.Sign(string(name[1]), version)
	}
	digest, held, err := r.push(worktree, tgz, string(name[1]), version, hash)
	if err != nil {
		return err
	}
	if held {
		return r.Sign(string(name[1]), version)
	}
	return r.sign(strings.TrimPrefix(r.repo, "oci://")+"/"+string(name[1])+"@"+digest, tgz)
}

// Sign signs again a version the registry holds and a cut uses again: a cut that stopped between
// the push and the signature leaves no chart unsigned once it runs again (a second signature of a
// signed chart is harmless).
func (r ociRegistry) Sign(name, version string) error {
	out, err := r.run("", "helm", "pull", r.repo+"/"+name, "--version", version, "--destination", r.tmp)
	if err != nil {
		return err
	}
	digest := digestLine.FindStringSubmatch(out)
	if digest == nil {
		return fmt.Errorf("helm pull %s %s printed no digest: %s", name, version, strings.TrimSpace(out))
	}
	tgz := filepath.Join(r.tmp, name+"-"+version+".tgz")
	if _, err := os.Stat(tgz); err != nil {
		return fmt.Errorf("helm pull wrote no %s: %w", tgz, err)
	}
	return r.sign(strings.TrimPrefix(r.repo, "oci://")+"/"+name+"@"+digest[1], tgz)
}

// sign is .github/actions/sign-and-attest: the signature (keyless, with the release key, or
// both), then the SPDX SBOM of the package attested.
func (r ociRegistry) sign(image, tgz string) error {
	if err := r.signature(image); err != nil {
		return err
	}
	version, err := r.run("", r.syft, "version")
	if err != nil {
		return err
	}
	if !strings.Contains(version, "1.43.0") {
		return fmt.Errorf("%s is not syft 1.43.0, the version every SBOM of the release is made with: %s", r.syft, strings.TrimSpace(version))
	}
	sbom := strings.TrimSuffix(tgz, ".tgz") + ".spdx.json"
	if _, err := r.run("", r.syft, "file:"+tgz, "-o", "spdx-json="+sbom); err != nil {
		return err
	}
	if st, err := os.Stat(sbom); err != nil || st.Size() == 0 {
		return fmt.Errorf("%s made no SBOM of %s", r.syft, tgz)
	}
	args := []string{"attest", "--yes"}
	if !r.keyless {
		args = append(args, "--key", r.signKey, "--tlog-upload=false")
	}
	return r.cosign(image, append(args, "--type", "spdxjson", "--predicate", sbom)...)
}

// signature signs image (<host>/<org>/<name>@<digest>): keyless, with the release key, or both.
func (r ociRegistry) signature(image string) error {
	if r.keyless {
		if err := r.cosign(image, "sign", "--yes"); err != nil {
			return err
		}
	}
	if r.signKey != "" {
		return r.cosign(image, "sign", "--yes", "--key", r.signKey, "--tlog-upload=false")
	}
	return nil
}

// logRunner writes each program it starts to w.
func logRunner(r runner, w io.Writer) runner {
	return func(dir, name string, args ...string) (string, error) {
		say(w, "batch: %s %s\n", name, strings.Join(args, " "))
		return r(dir, name, args...)
	}
}
