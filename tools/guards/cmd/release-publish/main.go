// Command release-publish holds every rule of the job publish of .github/workflows/release-train.yaml
// (FND-144): a candidate that passed the verdict is built into a release, the bill of materials,
// the kit and the provider packs are published at the root origin and signed, and the channel
// moves last, once. The workflow only calls it; wiring_test.go holds its calls by value. A refusal
// exits 1; a usage error, or a file that cannot be read or written, exits 2.
//
// verdict -verdict <file> -candidate <id> reads the JSON of scripts/acceptance-gate.py verdict
// --json and refuses unless every required check is green, every required check proven in the
// cloud is green on a pair of records of this candidate (a green pair of an earlier candidate is
// no verdict on this one), at least one is, and every reason is one of the two the verdict writes
// for a green check (any other is not measured). It prints version=<V>, the release version of
// the candidate: 1.<yyyymmdd>.<hhmmss> of the time of its cut, without leading zeros, so one
// candidate is one version and a later cut a higher one.
//
// push -release-dir <dir> -origin <host> -key <public key> [-oras] [-cosign] publishes at the
// origin, each at <path>:<version>, the provider packs and the kit of the builder's OCI layout
// <dir>/oci, and last the bill of materials: release.yaml as the one layer of an OCI layout it
// writes into <dir>/bom, whose bytes are a function of release.yaml alone. A version tag that
// holds the digest already is left as it is; one that holds another digest is refused (a
// published version never changes), and so is a read that fails for another reason than "not
// found" (not measured), a layout entry release.yaml does not list, and a push after which the
// tag does not hold the digest. It prints the references, digests and bill-of-materials sources
// of the two signing steps, and sign=false only when both already verify with the release key,
// so a second run signs nothing.
//
// channel -release-dir <dir> -origin <host> -channel <c> -key <public key> [-oras] [-cosign]
// moves the tag <c> of catalyst-kit and, last, of catalyst-bom to the digests of this release,
// and only when release.yaml names the channel <c>, the version tag of each holds the digest of
// this release, both verify with the release key, and every artifact release.yaml lists is
// present at the origin by digest (the copy is complete; each one missing is named). A channel
// tag that holds the digest already is left as it is.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	schemaVersion = "release.catalyst.openova.io/v1"
	refAnnotation = "org.opencontainers.image.ref.name"
	ociManifest   = "application/vnd.oci.image.manifest.v1+json"
	// localGreen and pairGreen are the reasons scripts/acceptance-gate.py verdict gives a green
	// required check: run by the local conformance pack, or PASS on a pair of cloud records.
	localGreen = "it does not run in the cloud; required, proven by the local conformance run"
)

var (
	digestRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	candidateRe = regexp.MustCompile(`^([0-9]{8})T([0-9]{6})Z-[0-9a-f]{7}$`)
	pairGreen   = regexp.MustCompile(`^PASS in [12] of 2 records of the pair, candidate (\S+)$`)
)

// refusal is a finding of a subcommand (exit 1), not a usage error.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const usage = "usage: release-publish verdict -verdict <file> -candidate <id> | " +
	"push -release-dir <dir> -origin <host> -key <public key> [-oras <program>] [-cosign <program>] | " +
	"channel -release-dir <dir> -origin <host> -channel <channel> -key <public key> [-oras <program>] [-cosign <program>]"

func run(args []string, out, errw io.Writer) int {
	err := errors.New(usage)
	if len(args) > 0 {
		if cmd := map[string]func([]string, io.Writer, io.Writer) error{"verdict": verdict, "push": push, "channel": channel}[args[0]]; cmd != nil {
			err = cmd(args[1:], out, errw)
		}
	}
	var r refusal
	switch {
	case err == nil:
		return 0
	case errors.As(err, &r):
		say(errw, "::error::release-publish: %s\n", r.msg)
		return 1
	}
	say(errw, "release-publish: %v\n", err)
	return 2
}

func verdict(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("verdict", flag.ContinueOnError)
	fs.SetOutput(errw)
	file := fs.String("verdict", "", "the output of scripts/acceptance-gate.py verdict --json")
	cand := fs.String("candidate", "", "the candidate of the flight, <id> of rc/<id>")
	if err := fs.Parse(args); err != nil || *file == "" || *cand == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	m := candidateRe.FindStringSubmatch(*cand)
	if m == nil {
		return refuse("the candidate %q is not <yyyymmdd>T<hhmmss>Z-<7 hex>", *cand)
	}
	raw, err := os.ReadFile(*file) // #nosec G304 -- the verdict file the workflow names
	if err != nil {
		return err
	}
	var v struct {
		Checks []struct {
			ID, State, Reason string
			Green             bool
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	var not []string
	required, proven := 0, 0
	for _, c := range v.Checks {
		if c.State != "required" {
			continue
		}
		required++
		p := pairGreen.FindStringSubmatch(c.Reason)
		switch {
		case !c.Green:
			not = append(not, fmt.Sprintf("%s is not green (%s)", c.ID, c.Reason))
		case c.Reason == localGreen:
		case p == nil:
			not = append(not, fmt.Sprintf("%s is green for a reason this command does not know, so it is not measured (%s)", c.ID, c.Reason))
		case p[1] != *cand:
			not = append(not, fmt.Sprintf("%s is green on a pair of candidate %s", c.ID, p[1]))
		default:
			proven++
		}
	}
	switch {
	case len(not) > 0:
		return refuse("the verdict did not pass for candidate %s: %d of %d required checks: %s", *cand, len(not), required, strings.Join(not, "; "))
	case proven == 0:
		return refuse("no required check is proven in the cloud on candidate %s", *cand)
	}
	hms := strings.TrimLeft(m[2], "0")
	if hms == "" {
		hms = "0"
	}
	say(errw, "release-publish: the verdict passed for candidate %s: %d required checks green, %d of them on a pair of its records\n", *cand, required, proven)
	_, err = fmt.Fprintf(out, "version=1.%s.%s\n", m[1], hms)
	return err
}

// release is the part of release.yaml (the JSON form the release builder writes) this command reads.
type release struct {
	SchemaVersion string `json:"schemaVersion"`
	Version       string `json:"version"`
	Channel       string `json:"channel"`
	Kit           struct {
		Path, Digest string
	} `json:"kit"`
	Artifacts []struct {
		Path, Digest, Kind string
	} `json:"artifacts"`
}

// readRelease reads <dir>/release.yaml and returns it with its bytes and the path of catalyst-bom.
func readRelease(dir string) (release, []byte, string, error) {
	var r release
	file := filepath.Join(dir, "release.yaml")
	raw, err := os.ReadFile(file) // #nosec G304 -- the output folder of the release builder
	if err != nil {
		return r, nil, "", err
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, nil, "", fmt.Errorf("%s: %w", file, err)
	}
	switch {
	case r.SchemaVersion != schemaVersion:
		return r, nil, "", refuse("%s: schemaVersion is %q, want %s", file, r.SchemaVersion, schemaVersion)
	case r.Version == "" || strings.ContainsAny(r.Version, ":@/ "):
		return r, nil, "", refuse("%s: the version %q cannot be a tag", file, r.Version)
	case path.Base(r.Kit.Path) != "catalyst-kit" || !digestRe.MatchString(r.Kit.Digest):
		return r, nil, "", refuse("%s: the kit is %s@%s, want <release path>/catalyst-kit and sha256: and 64 hex characters", file, r.Kit.Path, r.Kit.Digest)
	case len(r.Artifacts) == 0:
		return r, nil, "", refuse("%s lists no artifact", file)
	}
	for i, a := range r.Artifacts {
		if a.Path == "" || !digestRe.MatchString(a.Digest) {
			return r, nil, "", refuse("%s: artifacts[%d] is %s@%s, want a path and sha256: and 64 hex characters", file, i, a.Path, a.Digest)
		}
	}
	return r, raw, path.Dir(r.Kit.Path) + "/catalyst-bom", nil
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int               `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// bomBlobs returns the blobs of catalyst-bom, the manifest last: release.yaml as one layer and
// the empty config, in the shape oras push gives one file, without a time.
func bomBlobs(rel []byte) [][]byte {
	config := []byte("{}")
	m, _ := json.Marshal(struct { // a struct of strings, ints and maps of strings always marshals
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		ArtifactType  string       `json:"artifactType"`
		Config        descriptor   `json:"config"`
		Layers        []descriptor `json:"layers"`
	}{2, ociManifest, "application/vnd.unknown.artifact.v1",
		descriptor{MediaType: "application/vnd.oci.empty.v1+json", Digest: digestOf(config), Size: len(config)},
		[]descriptor{{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: digestOf(rel), Size: len(rel),
			Annotations: map[string]string{"org.opencontainers.image.title": "release.yaml"}}}})
	return [][]byte{config, rel, m}
}

// writeBom writes the OCI layout <dir>/bom that holds catalyst-bom and returns the digest of its manifest.
func writeBom(dir string, rel []byte) (string, error) {
	blobs := bomBlobs(rel)
	m := blobs[len(blobs)-1]
	lay := filepath.Join(dir, "bom")
	if err := os.MkdirAll(filepath.Join(lay, "blobs", "sha256"), 0o750); err != nil {
		return "", err
	}
	for _, b := range blobs {
		if err := os.WriteFile(filepath.Join(lay, "blobs", "sha256", strings.TrimPrefix(digestOf(b), "sha256:")), b, 0o600); err != nil {
			return "", err
		}
	}
	idx, _ := json.Marshal(struct { // as above
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
	}{2, "application/vnd.oci.image.index.v1+json", []descriptor{{MediaType: ociManifest, Digest: digestOf(m), Size: len(m)}}})
	if err := os.WriteFile(filepath.Join(lay, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`+"\n"), 0o600); err != nil {
		return "", err
	}
	return digestOf(m), os.WriteFile(filepath.Join(lay, "index.json"), append(idx, '\n'), 0o600)
}

// registry runs oras and cosign against the origin.
type registry struct {
	origin, oras, cosign, key string
	errw                      io.Writer
}

// resolve reads the digest ref names at the origin; found is false when the registry says it
// does not know it. Any other failure is an error: a tag that cannot be read is not measured.
func (g registry) resolve(ref string) (digest string, found bool, err error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(g.oras, "resolve", g.origin+"/"+ref) // #nosec G204 -- oras with a reference of release.yaml
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		// oras 1.2.2 ends the answer 404 of the registry with ": not found".
		if strings.HasSuffix(msg, g.origin+"/"+ref+": not found") {
			return "", false, nil
		}
		return "", false, refuse("%s/%s cannot be read, so it is not measured: %v %s", g.origin, ref, err, msg)
	}
	d := strings.TrimSpace(stdout.String())
	if !digestRe.MatchString(d) {
		return "", false, refuse("oras resolve %s/%s printed %q, not sha256: and 64 hex characters", g.origin, ref, d)
	}
	return d, true, nil
}

func (g registry) write(args ...string) error {
	b, err := exec.Command(g.oras, args...).CombinedOutput() // #nosec G204 -- oras with references of release.yaml
	_, _ = g.errw.Write(b)
	if err != nil {
		return refuse("oras %s failed: %v", strings.Join(args, " "), err)
	}
	return nil
}

// signed is true when cosign verifies ref with the release key.
func (g registry) signed(ref string) bool {
	cmd := exec.Command(g.cosign, "verify", "--key", g.key, "--insecure-ignore-tlog=true", g.origin+"/"+ref) // #nosec G204 -- cosign with a reference of release.yaml
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run() == nil
}

// publish puts the manifest digest of the layout lay at <path>:<version>, once.
func (g registry) publish(lay, p, version, digest string) error {
	ref := p + ":" + version
	got, found, err := g.resolve(ref)
	switch {
	case err != nil:
		return err
	case found && got == digest:
		say(g.errw, "release-publish: %s/%s holds %s already\n", g.origin, ref, digest)
		return nil
	case found:
		return refuse("%s/%s holds %s, not %s of this release: a published version never changes", g.origin, ref, got, digest)
	}
	if err := g.write("cp", "--from-oci-layout", lay+"@"+digest, g.origin+"/"+ref); err != nil {
		return err
	}
	if got, _, err = g.resolve(ref); err != nil || got != digest {
		return errors.Join(err, refuse("%s/%s holds %q after the push, not %s", g.origin, ref, got, digest))
	}
	say(g.errw, "release-publish: published %s/%s %s\n", g.origin, ref, digest)
	return nil
}

func registryFlags(name string, errw io.Writer) (*flag.FlagSet, *string, *registry) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errw)
	g := &registry{errw: errw}
	dir := fs.String("release-dir", "", "the output folder of the release builder")
	fs.StringVar(&g.origin, "origin", "", "the root origin registry, a host")
	fs.StringVar(&g.key, "key", "", "the public half of the release key, keys/release-cosign.pub")
	fs.StringVar(&g.oras, "oras", "oras", "the oras program")
	fs.StringVar(&g.cosign, "cosign", "cosign", "the cosign program")
	return fs, dir, g
}

func push(args []string, out, errw io.Writer) error {
	fs, dir, g := registryFlags("push", errw)
	if err := fs.Parse(args); err != nil || *dir == "" || g.origin == "" || g.key == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	r, raw, bomPath, err := readRelease(*dir)
	if err != nil {
		return err
	}
	lay := filepath.Join(*dir, "oci")
	idx, err := os.ReadFile(filepath.Join(lay, "index.json")) // #nosec G304 -- the builder's layout
	if err != nil {
		return err
	}
	var index struct{ Manifests []descriptor }
	if err := json.Unmarshal(idx, &index); err != nil {
		return fmt.Errorf("%s/index.json: %w", lay, err)
	}
	packs := map[string]string{}
	for _, a := range r.Artifacts {
		if a.Kind == "provider-pack" {
			packs[a.Path] = a.Digest
		}
	}
	type item struct{ path, digest string }
	var items []item
	seen := map[string]bool{}
	for _, m := range index.Manifests {
		p, tag, _ := strings.Cut(m.Annotations[refAnnotation], ":")
		want, ok := packs[p]
		if p == r.Kit.Path {
			want, ok = r.Kit.Digest, true
		}
		if !ok || tag != r.Version || m.Digest != want {
			return refuse("%s/index.json holds %s:%s@%s, which release.yaml does not list as its kit or a provider pack of version %s", lay, p, tag, m.Digest, r.Version)
		}
		seen[p] = true
		if p != r.Kit.Path {
			items = append(items, item{p, m.Digest})
		}
	}
	for p := range packs {
		if !seen[p] {
			return refuse("release.yaml lists the provider pack %s, which %s/index.json does not hold", p, lay)
		}
	}
	if !seen[r.Kit.Path] {
		return refuse("%s/index.json does not hold the kit %s", lay, r.Kit.Path)
	}
	// The last check of the layout, before the first write: a version once pushed is never written again.
	kitSbom, err := kitContent(lay, r.Kit.Digest)
	if err != nil {
		return err
	}
	bom, err := writeBom(*dir, raw)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := g.publish(lay, it.path, r.Version, it.digest); err != nil {
			return err
		}
	}
	if err := g.publish(lay, r.Kit.Path, r.Version, r.Kit.Digest); err != nil {
		return err
	}
	if err := g.publish(filepath.Join(*dir, "bom"), bomPath, r.Version, bom); err != nil {
		return err
	}
	sign := !g.signed(bomPath+"@"+bom) || !g.signed(r.Kit.Path+"@"+r.Kit.Digest)
	_, err = fmt.Fprintf(out, "bom-ref=%s/%s\nbom=%s\nbom-sbom=file:%s\nkit-ref=%s/%s\nkit=%s\nkit-sbom=file:%s\nsign=%t\n",
		g.origin, bomPath, bom, filepath.Join(*dir, "release.yaml"), g.origin, r.Kit.Path, r.Kit.Digest, kitSbom, sign)
	return err
}

// kitContent is the path of the kit's one layer in the layout, the packed kit the attestation describes.
func kitContent(lay, digest string) (string, error) {
	blob := func(d string) string { return filepath.Join(lay, "blobs", "sha256", strings.TrimPrefix(d, "sha256:")) }
	raw, err := os.ReadFile(blob(digest)) // #nosec G304 -- a blob of the builder's layout
	if err != nil {
		return "", err
	}
	var m struct{ Layers []descriptor }
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Layers) != 1 || !digestRe.MatchString(m.Layers[0].Digest) {
		return "", refuse("the kit manifest %s is not a manifest with one layer (%v)", digest, err)
	}
	if fi, err := os.Stat(blob(m.Layers[0].Digest)); err != nil || fi.Size() == 0 {
		return "", refuse("the layer %s of the kit is not in %s", m.Layers[0].Digest, lay)
	}
	return blob(m.Layers[0].Digest), nil
}

func channel(args []string, out, errw io.Writer) error {
	fs, dir, g := registryFlags("channel", errw)
	ch := fs.String("channel", "", "the channel tag to move")
	if err := fs.Parse(args); err != nil || *dir == "" || g.origin == "" || g.key == "" || *ch == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	r, raw, bomPath, err := readRelease(*dir)
	if err != nil {
		return err
	}
	if r.Channel != *ch {
		return refuse("release.yaml names the channel %q, not %q", r.Channel, *ch)
	}
	blobs := bomBlobs(raw)
	moves := []struct{ path, digest string }{{r.Kit.Path, r.Kit.Digest}, {bomPath, digestOf(blobs[len(blobs)-1])}}
	var not []string
	for _, m := range moves {
		got, found, err := g.resolve(m.path + ":" + r.Version)
		switch {
		case err != nil:
			return err
		case !found:
			not = append(not, fmt.Sprintf("%s:%s is not published", m.path, r.Version))
		case got != m.digest:
			not = append(not, fmt.Sprintf("%s:%s holds %s, not %s of this release", m.path, r.Version, got, m.digest))
		case !g.signed(m.path + "@" + m.digest):
			not = append(not, fmt.Sprintf("%s@%s does not verify with the release key", m.path, m.digest))
		}
	}
	missing := 0
	for _, a := range r.Artifacts {
		_, found, err := g.resolve(a.Path + "@" + a.Digest)
		if err != nil {
			return err
		}
		if !found {
			missing++
			not = append(not, fmt.Sprintf("the %s %s@%s is not at the origin", a.Kind, a.Path, a.Digest))
		}
	}
	if len(not) > 0 {
		return refuse("the channel %s stays where it was, because %d of %d artifacts are at %s and: %s", *ch, len(r.Artifacts)-missing, len(r.Artifacts), g.origin, strings.Join(not, "; "))
	}
	for _, m := range moves {
		ref := m.path + ":" + *ch
		got, found, err := g.resolve(ref)
		if err != nil {
			return err
		}
		if found && got == m.digest {
			say(out, "%s/%s holds %s (version %s) already\n", g.origin, ref, m.digest, r.Version)
			continue
		}
		if err := g.write("tag", g.origin+"/"+m.path+"@"+m.digest, *ch); err != nil {
			return err
		}
		if got, _, err = g.resolve(ref); err != nil || got != m.digest {
			return errors.Join(err, refuse("%s/%s holds %q after the tag, not %s", g.origin, ref, got, m.digest))
		}
		say(out, "%s/%s moved to %s (version %s)\n", g.origin, ref, m.digest, r.Version)
	}
	return nil
}
