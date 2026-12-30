// Command release-publish holds every rule of the release of .github/workflows/release-train.yaml
// (FND-144): A RELEASE IS BUILT ONCE AND PROMOTED BY DIGEST. Before its flight a candidate is built
// once, signed, attested, and staged under its own tag in a candidates repository apart from the
// releases; the flight refuses, before its wipe (on a resume, before its fire), a candidate whose
// staged artifacts do not hold the recorded digests, do not verify with the release key or have no
// attestation; after a passed verdict the job publish builds nothing: it copies those digests with
// their signatures and attestations into the release repository, verifies them there, sets the
// version tags, and moves the channel last. The workflow only calls it; wiring_test.go holds its
// calls by value. A refusal exits 1; a usage error, or a file that cannot be read or written, exits 2.
//
// The job sign attests every staged artifact it signs: each provider pack, the kit, the image list and
// the bill of materials. An attestation is the tag sha256-<hex>.att that cosign 2.4.1 writes beside what it
// attests; .github/actions/sign-and-attest writes it keyless on GitHub's runners and with the
// release key on the repository's own runner, so this command holds that the tag is there and,
// after a copy, that the release holds the candidate's digest of it; it does not verify who
// attested. A staged artifact without it is not ready at every step: record lists it, so a re-run
// of the job sign attests it, and check and promote refuse it with a sentence that names it.
//
// The candidate <id> of rc/<id>, <yyyymmdd>T<hhmmss>Z-<7 hex>, is the tag of its staged artifacts
// as it is (a valid OCI tag), and its release version is 1.<yyyymmdd>.<hhmmss> without leading
// zeros. The candidates repository <C> (openova-io/release-candidates) holds the kit and the bill
// of materials of the release root R, the folder of the kit's path (openova-io/release), at
// <C>/catalyst-kit and <C>/catalyst-bom, and a provider pack under the parent of R at <C>/<its path
// below that parent> (openova-io/provider-packs/huawei at <C>/provider-packs/huawei). A <C> that
// is R, holds R or lies inside R, or that maps an artifact onto a path of the release, is refused:
// a candidate is never pushed into the release repository and never gets a version tag before the
// verdict.
//
// verdict -verdict <file> -candidate <id> reads the JSON of scripts/acceptance-gate.py verdict
// --json and refuses unless every required check is green, every required check proven in the
// cloud is green on a pair of records of this candidate (a green pair of an earlier candidate is
// no verdict on this one), at least one is, and every reason is one of the two the verdict writes
// for a green check (any other is not measured). It prints version=<V>, the release version of
// the candidate: one candidate is one version and a later cut a higher one.
//
// staged -candidate <id> -origin <host> -candidates <C> -resume <true|false> -key <public key> [-oras] [-cosign] prints
// version=<V> and built=true when <C>/catalyst-bom:<id> is at the origin (pushed last, so the
// candidate was staged whole: a stage exit, a candidate given again, a resume, a re-run; it is
// never built a second time), else built=false. A resume (-resume true: its flight wiped the
// environment already) builds nothing: of a candidate that was never staged it prints nothing and
// refuses, before anything is built, because no check passed on it before the wipe, so it cannot
// be promoted, and a resume does not spend the build of the job stage (up to 180 minutes) on it.
// The third line is list=true when the image list must be built from the candidate's commit: to be
// staged (built=false), or because the staged one does not verify with the release key, so record
// compares it before the job sign signs it. It is list=false for a signed list and for a candidate
// staged before the train wrote lists.
//
// stage -candidate <id> -release-dir <dir> -origin <host> -candidates <C> [-oras] pushes what the
// release builder wrote into <dir> with the candidate's version: the provider packs and the kit of
// its OCI layout <dir>/oci, the candidate's image list <dir>/images.txt, and last the bill of
// materials, release.yaml as the one layer of an OCI layout it writes into <dir>/bom, whose bytes
// are a function of release.yaml alone, each at <candidate path>:<id>, the list at
// <C>/catalyst-images:<id>. The list is what an installation of the candidate pulls, as
// scripts/check-mothership-proxy-image-path.sh --list-only --release-list writes it: three lines
// that name its form, its candidate and its commit, then one reference per line, sorted. A list
// that is missing, is of another candidate or commit or is not of that form is refused before the
// first write. Before them it pushes each node artifact of release.yaml, a file the first boot of a
// new installation takes from the origin, straight to the path and the tag release.yaml gives it:
// the check of the candidate installs it, and the tag is the file's own version, the same in every
// release that carries the file. A node reads it without a login, so each is read back that way;
// one that cannot be read is named in a warning, because the first boot then falls back to the
// internet. A tag that holds the digest already is left as it is; one that holds
// another digest is refused (a candidate is built once: its tags never change), and so is a read
// that fails for another reason than "not found" (not measured), a layout entry release.yaml does
// not list, a release.yaml of another version, and a push after which the tag does not hold the
// digest.
//
// record -candidate <id> -origin <host> -candidates <C> -key <public key> [-list <file>] [-oras] [-cosign] reads
// the staged candidate: its bill of materials at <C>/catalyst-bom:<id>, which must be the one this
// command writes from its release.yaml, of the candidate's version, and the kit and every provider
// pack at their tag <id>, each holding the digest that release.yaml lists, and the image list, which
// must be one of this candidate; a candidate staged before the train wrote lists has none, and the
// check before its installation builds the list itself. The list is signed, attested and checked like
// the others and stays in the candidates repository: promote and channel do not move it. A list that
// does not verify with the release key is handed to the job sign only when it is the one built from the
// candidate's commit in this run, <file>: without <file>, or when one line differs, record refuses,
// because a list that was changed after the stage would be signed as the candidate's own. It prints version=,
// bom=, kit=, staged= (each <reference>:<id>@<digest>), unsigned= (the matrix of the job sign:
// each staged artifact that is not ready, because it does not verify with the release key or has
// no attestation), unattested= (each <reference>@<digest> without attestation) and sign=false
// only when every one verifies and is attested, so a re-run signs nothing; it names on stderr each
// one that is not ready and what it lacks.
//
// content -ref <reference> -digest <digest> -dest <dir> [-oras] fetches the manifest
// <reference>@<digest>, refuses one that is not of that digest or has not one layer, writes its
// layer into <dir>, refused when it is not of its digest, and prints sbom-source=file:<the layer>,
// what the signing action attests.
//
// check -candidate <id> -origin <host> -candidates <C> -bom <digest> -kit <digest> -key <public key>
// [-oras] [-cosign] is the flight's check before its wipe (on a resume, before its fire): the
// reading of record, and a refusal when the bill of materials or the kit at the candidate's tag is
// not the recorded digest, or a staged artifact does not verify with the release key or has no
// attestation. It prints the staged digests.
//
// images -candidate <id> -origin <host> -candidates <C> -key <public key> -dest <file> [-oras]
// [-cosign] reads the candidate's image list for the check before an installation: it refuses a list
// that does not verify with the release key, that names another candidate or whose commit is not the
// candidate's, writes its references into <file>, one per line, and prints commit=<the full commit
// it was built from>. Of a candidate that has no list it writes nothing and prints commit=none; any
// other failed read is a refusal, so a list that cannot be judged is never taken for one that is
// not there.
//
// promote -verdict <file> -candidate <id> -origin <host> -candidates <C> -bom <digest> -kit <digest>
// -release-dir <dir> -key <public key> [-oras] [-cosign] builds nothing. It refuses what verdict
// and check refuse, and, before its first write, a version tag <path>:<V> of any of them that holds
// another digest (a published version never changes) or cannot be read. Then for each, the
// provider packs, the kit and last the bill of materials: one whose version tag holds its digest,
// verifies there and holds the candidate's attestation is left as it is; else it copies
// <candidate path>@<digest> to <path> by digest (oras cp, no tag) with its signature and its
// attestation: the tags sha256-<hex>.sig and .att that cosign 2.4.1 writes in the repository of
// what it signs, which are no OCI referrers, so oras cp -r would not carry them. It refuses unless
// the copy is at <path>@<digest>, verifies there with the release key, and its tag .att there
// holds the digest of the candidate's, and only then sets the version tag, read back. It writes
// the bill of materials' release.yaml into <dir> for channel.
//
// channel -release-dir <dir> -origin <host> -channel <c> -key <public key> [-oras] [-cosign]
// moves the tag <c> of catalyst-kit and, last, of catalyst-bom to the digests of this release,
// and only when release.yaml names the channel <c>, the version tag of each holds the digest of
// this release, both verify with the release key, and every artifact release.yaml lists is
// present at the origin by digest (the copy is complete; each one missing is named). A channel
// tag that holds the digest already is left as it is, so a run that stopped after the kit's tag
// moved and before the bill of materials' did (a refusal that names both) is repaired by a run
// again: it reads both back and moves only the one behind.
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
	"strconv"
	"strings"
)

const (
	schemaVersion   = "release.catalyst.openova.io/v1"
	refAnnotation   = "org.opencontainers.image.ref.name"
	titleAnnotation = "org.opencontainers.image.title"
	ociManifest     = "application/vnd.oci.image.manifest.v1+json"
	providerPack    = "provider-pack"
	nodeArtifact    = "node-artifact"
	// listForm, listCand and listCommit begin the three lines at the head of an image list.
	listForm   = "# catalyst-images/v1"
	listCand   = "# candidate "
	listCommit = "# commit "
	// localGreen and pairGreen are the reasons scripts/acceptance-gate.py verdict gives a green
	// required check: run by the local conformance pack, or PASS on a pair of cloud records.
	localGreen = "it does not run in the cloud; required, proven by the local conformance run"
)

var (
	digestRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	candidateRe = regexp.MustCompile(`^([0-9]{8})T([0-9]{6})Z-[0-9a-f]{7}$`)
	commitRe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// imageRe is an image reference with its registry and its tag or digest.
	imageRe   = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[0-9]+)?/)?[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[0-9a-f]{64})?$`)
	pairGreen = regexp.MustCompile(`^PASS in [12] of 2 records of the pair, candidate (\S+)$`)
	// repoRe is a repository path of the OCI distribution specification.
	repoRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
)

// refusal is a finding of a subcommand (exit 1), not a usage error.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const usage = "usage: release-publish verdict -verdict <file> -candidate <id> | " +
	"staged -candidate <id> -origin <host> -candidates <path> -resume <true|false> -key <public key> [-oras <program>] [-cosign <program>] | " +
	"stage -candidate <id> -release-dir <dir> -origin <host> -candidates <path> [-oras <program>] | " +
	"record -candidate <id> -origin <host> -candidates <path> -key <public key> [-list <file>] [-oras <program>] [-cosign <program>] | " +
	"content -ref <reference> -digest <digest> -dest <dir> [-oras <program>] | " +
	"check -candidate <id> -origin <host> -candidates <path> -bom <digest> -kit <digest> -key <public key> [-oras <program>] [-cosign <program>] | " +
	"images -candidate <id> -origin <host> -candidates <path> -key <public key> -dest <file> [-oras <program>] [-cosign <program>] | " +
	"promote -verdict <file> -candidate <id> -origin <host> -candidates <path> -bom <digest> -kit <digest> -release-dir <dir> -key <public key> [-oras <program>] [-cosign <program>] | " +
	"channel -release-dir <dir> -origin <host> -channel <channel> -key <public key> [-oras <program>] [-cosign <program>]"

func run(args []string, out, errw io.Writer) int {
	err := errors.New(usage)
	if len(args) > 0 {
		cmds := map[string]func([]string, io.Writer, io.Writer) error{"verdict": verdict, "staged": staged, "stage": stage,
			"record": record, "content": content, "check": check, "images": images, "promote": promote, "channel": channel}
		if cmd := cmds[args[0]]; cmd != nil {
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

// versionOf is the release version of the candidate <id>.
func versionOf(cand string) (string, error) {
	m := candidateRe.FindStringSubmatch(cand)
	if m == nil {
		return "", refuse("the candidate %q is not <yyyymmdd>T<hhmmss>Z-<7 hex>", cand)
	}
	hms := strings.TrimLeft(m[2], "0")
	if hms == "" {
		hms = "0"
	}
	return "1." + m[1] + "." + hms, nil
}

func verdict(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("verdict", flag.ContinueOnError)
	fs.SetOutput(errw)
	file := fs.String("verdict", "", "the output of scripts/acceptance-gate.py verdict --json")
	cand := fs.String("candidate", "", "the candidate of the flight, <id> of rc/<id>")
	if err := fs.Parse(args); err != nil || *file == "" || *cand == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	version, err := passed(*file, *cand, errw)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "version=%s\n", version)
	return err
}

// passed is the rule of verdict: the version of the candidate when its verdict passed.
func passed(file, cand string, errw io.Writer) (string, error) {
	version, err := versionOf(cand)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(file) // #nosec G304 -- the verdict file the workflow names
	if err != nil {
		return "", err
	}
	var v struct {
		Checks []struct {
			ID, State, Reason string
			Green             bool
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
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
		case p[1] != cand:
			not = append(not, fmt.Sprintf("%s is green on a pair of candidate %s", c.ID, p[1]))
		default:
			proven++
		}
	}
	switch {
	case len(not) > 0:
		return "", refuse("the verdict did not pass for candidate %s: %d of %d required checks: %s", cand, len(not), required, strings.Join(not, "; "))
	case proven == 0:
		return "", refuse("no required check is proven in the cloud on candidate %s", cand)
	}
	say(errw, "release-publish: the verdict passed for candidate %s: %d required checks green, %d of them on a pair of its records\n", cand, required, proven)
	return version, nil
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
		Tags               []string
	} `json:"artifacts"`
}

// readRelease reads <dir>/release.yaml and returns it with its bytes and the path of catalyst-bom.
func readRelease(dir string) (release, []byte, string, error) {
	file := filepath.Join(dir, "release.yaml")
	raw, err := os.ReadFile(file) // #nosec G304 -- the output folder of the release builder, or of promote
	if err != nil {
		return release{}, nil, "", err
	}
	r, bomPath, err := parseRelease(raw, file)
	return r, raw, bomPath, err
}

// parseRelease reads the bytes of a release.yaml that where names.
func parseRelease(raw []byte, where string) (release, string, error) {
	var r release
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, "", refuse("%s is not the JSON of a release.yaml: %v", where, err)
	}
	switch {
	case r.SchemaVersion != schemaVersion:
		return r, "", refuse("%s: schemaVersion is %q, want %s", where, r.SchemaVersion, schemaVersion)
	case r.Version == "" || strings.ContainsAny(r.Version, ":@/ "):
		return r, "", refuse("%s: the version %q cannot be a tag", where, r.Version)
	case path.Base(r.Kit.Path) != "catalyst-kit" || !digestRe.MatchString(r.Kit.Digest):
		return r, "", refuse("%s: the kit is %s@%s, want <release path>/catalyst-kit and sha256: and 64 hex characters", where, r.Kit.Path, r.Kit.Digest)
	case len(r.Artifacts) == 0:
		return r, "", refuse("%s lists no artifact", where)
	}
	for i, a := range r.Artifacts {
		if a.Path == "" || !digestRe.MatchString(a.Digest) {
			return r, "", refuse("%s: artifacts[%d] is %s@%s, want a path and sha256: and 64 hex characters", where, i, a.Path, a.Digest)
		}
	}
	return r, path.Dir(r.Kit.Path) + "/catalyst-bom", nil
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

// bomBlobs returns the blobs of catalyst-bom, the manifest last.
func bomBlobs(rel []byte) [][]byte { return fileBlobs("release.yaml", rel) }

// fileBlobs returns the blobs of an artifact of one file, the manifest last: the file as one layer
// and the empty config, in the shape oras push gives one file, without a time.
func fileBlobs(name string, b []byte) [][]byte {
	config := []byte("{}")
	m, _ := json.Marshal(struct { // a struct of strings, ints and maps of strings always marshals
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		ArtifactType  string       `json:"artifactType"`
		Config        descriptor   `json:"config"`
		Layers        []descriptor `json:"layers"`
	}{2, ociManifest, "application/vnd.unknown.artifact.v1",
		descriptor{MediaType: "application/vnd.oci.empty.v1+json", Digest: digestOf(config), Size: len(config)},
		[]descriptor{{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: digestOf(b), Size: len(b),
			Annotations: map[string]string{titleAnnotation: name}}}})
	return [][]byte{config, b, m}
}

// writeBom writes the OCI layout <dir>/bom that holds catalyst-bom and returns the digest of its manifest.
func writeBom(dir string, rel []byte) (string, error) {
	return writeLayout(filepath.Join(dir, "bom"), bomBlobs(rel))
}

// writeLayout writes the OCI layout lay of blobs, the manifest last, and returns the manifest's digest.
func writeLayout(lay string, blobs [][]byte) (string, error) {
	m := blobs[len(blobs)-1]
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

// item is one artifact the train stages and promotes: its kind, its path in the release, its path
// in the candidates repository and its digest.
type item struct{ kind, path, cand, digest string }

// plan is a release and the items of it the train moves: the provider packs in the order of
// release.yaml, the kit, and last the bill of materials. images is the candidate's image list, which
// is staged and signed with them and never promoted, and list its bytes; nil for a candidate that has none.
type plan struct {
	r      release
	raw    []byte
	items  []item
	images *item
	list   []byte
}

// staged are the items at the candidate's tag: those the train moves, and after them the image list.
func (p plan) staged() []item {
	if p.images == nil {
		return p.items
	}
	return append(append([]item{}, p.items...), *p.images)
}

func (p plan) bom() item { return p.items[len(p.items)-1] }
func (p plan) kit() item { return p.items[len(p.items)-2] }

// planOf places each item of r in the candidates repository cands, and refuses a cands that is
// not apart from the release root.
func planOf(r release, raw []byte, bomPath, cands string) (plan, error) {
	root := path.Dir(r.Kit.Path)
	parent := path.Dir(root)
	switch {
	case !repoRe.MatchString(cands):
		return plan{}, refuse("the candidates repository %q is not a repository path", cands)
	case cands == root || strings.HasPrefix(cands, root+"/") || strings.HasPrefix(root, cands+"/"):
		return plan{}, refuse("the candidates repository %s is not apart from the release repository %s: a candidate is never pushed among the releases", cands, root)
	}
	candOf := func(p string) string {
		switch {
		case strings.HasPrefix(p, root+"/"):
			return cands + "/" + strings.TrimPrefix(p, root+"/")
		case parent != "." && strings.HasPrefix(p, parent+"/"):
			return cands + "/" + strings.TrimPrefix(p, parent+"/")
		}
		return ""
	}
	var items []item
	for _, a := range r.Artifacts {
		if a.Kind == providerPack {
			items = append(items, item{providerPack, a.Path, candOf(a.Path), a.Digest})
		}
	}
	blobs := bomBlobs(raw)
	items = append(items, item{"kit", r.Kit.Path, candOf(r.Kit.Path), r.Kit.Digest}, item{"bill of materials", bomPath, candOf(bomPath), digestOf(blobs[len(blobs)-1])})
	inRelease := map[string]bool{}
	for _, it := range items {
		inRelease[it.path] = true
	}
	for _, it := range items {
		switch {
		case it.cand == "":
			return plan{}, refuse("the %s %s is outside %s, so it has no place in the candidates repository %s", it.kind, it.path, parent, cands)
		case inRelease[it.cand]:
			return plan{}, refuse("the candidates repository %s places the %s %s at %s, a path of the release: a candidate is never pushed among the releases", cands, it.kind, it.path, it.cand)
		}
	}
	return plan{r: r, raw: raw, items: items}, nil
}

// imagesItem is the image list of a candidate, whose manifest is digest.
func imagesItem(cands, digest string) *item {
	return &item{kind: "image list", path: "(not promoted)", cand: cands + "/catalyst-images", digest: digest}
}

// imageList reads the image list raw that where names, and returns its commit and its references.
// It refuses one that is not of the form stage documents, or is not of the candidate cand.
func imageList(raw []byte, cand, where string) (commit string, refs []string, err error) {
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) < 4 || lines[0] != listForm || !strings.HasPrefix(lines[1], listCand) || !strings.HasPrefix(lines[2], listCommit) {
		return "", nil, refuse("%s is not an image list: want the lines %q, %q and %q and at least one image", where, listForm, listCand+"<id>", listCommit+"<commit>")
	}
	if got := strings.TrimPrefix(lines[1], listCand); got != cand {
		return "", nil, refuse("%s is the image list of the candidate %q, not of %s", where, got, cand)
	}
	commit, refs = strings.TrimPrefix(lines[2], listCommit), lines[3:]
	if !commitRe.MatchString(commit) || !strings.HasSuffix(cand, "-"+commit[:7]) {
		return "", nil, refuse("%s was built from the commit %q, which is not the commit of the candidate %s", where, commit, cand)
	}
	for i, ref := range refs {
		if !imageRe.MatchString(ref) || i > 0 && refs[i-1] >= ref {
			return "", nil, refuse("%s: line %d, %q, is not an image reference in its sorted place", where, i+4, ref)
		}
	}
	return commit, refs, nil
}

// stagedImages reads the image list of the candidate cand: its item and its bytes, or nil when the
// origin holds none.
func stagedImages(g registry, cand, cands string) (*item, []byte, error) {
	ref := cands + "/catalyst-images"
	digest, found, err := g.resolve(ref + ":" + cand)
	if err != nil || !found {
		return nil, nil, err
	}
	_, raw, err := g.layer(ref, digest)
	return imagesItem(cands, digest), raw, err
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

// fetch runs a read of oras whose output is the content of ref@digest, and refuses content that
// is not of that digest: what the command reads is checked, not trusted.
func (g registry) fetch(ref, digest string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(g.oras, append(args, g.origin+"/"+ref+"@"+digest)...) // #nosec G204 -- oras with a reference of release.yaml
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, refuse("oras %s %s/%s@%s failed: %v %s", strings.Join(args, " "), g.origin, ref, digest, err, strings.TrimSpace(stderr.String()))
	}
	if got := digestOf(stdout.Bytes()); got != digest {
		return nil, refuse("oras %s %s/%s@%s gave content of %s", strings.Join(args, " "), g.origin, ref, digest, got)
	}
	return stdout.Bytes(), nil
}

// layer reads the manifest ref@digest and returns its one layer and the layer's bytes.
func (g registry) layer(ref, digest string) (descriptor, []byte, error) {
	raw, err := g.fetch(ref, digest, "manifest", "fetch")
	if err != nil {
		return descriptor{}, nil, err
	}
	var m struct{ Layers []descriptor }
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Layers) != 1 || !digestRe.MatchString(m.Layers[0].Digest) {
		return descriptor{}, nil, refuse("%s/%s@%s is not a manifest with one layer (%v)", g.origin, ref, digest, err)
	}
	b, err := g.fetch(ref, m.Layers[0].Digest, "blob", "fetch", "--output", "-")
	return m.Layers[0], b, err
}

// signed is true when cosign verifies ref with the release key.
func (g registry) signed(ref string) bool {
	cmd := exec.Command(g.cosign, "verify", "--key", g.key, "--insecure-ignore-tlog=true", g.origin+"/"+ref) // #nosec G204 -- cosign with a reference of release.yaml
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run() == nil
}

// publish puts the manifest digest of the layout lay at <path>:<tag>, once.
func (g registry) publish(lay, p, tag, digest string) error {
	ref := p + ":" + tag
	got, found, err := g.resolve(ref)
	switch {
	case err != nil:
		return err
	case found && got == digest:
		say(g.errw, "release-publish: %s/%s holds %s already\n", g.origin, ref, digest)
		return nil
	case found:
		return refuse("%s/%s holds %s, not %s: a candidate is built once and its tags never change", g.origin, ref, got, digest)
	}
	if err := g.write("cp", "--from-oci-layout", lay+"@"+digest, g.origin+"/"+ref); err != nil {
		return err
	}
	if got, _, err = g.resolve(ref); err != nil || got != digest {
		return errors.Join(err, refuse("%s/%s holds %q after the push, not %s", g.origin, ref, got, digest))
	}
	say(g.errw, "release-publish: pushed %s/%s %s\n", g.origin, ref, digest)
	return nil
}

// sigTags are the tags in which cosign 2.4.1 keeps the signature and the attestation of digest.
func sigTags(digest string) (sig, att string) {
	h := "sha256-" + strings.TrimPrefix(digest, "sha256:")
	return h + ".sig", h + ".att"
}

// opts are the flags of a subcommand; parse defines only those it names, and requires each.
type opts struct {
	g                                            registry
	cand, cands, dir, verdict, bom, kit, ch, ref string
	digest, dest, resume, list                   string
}

func parse(name string, args []string, errw io.Writer, need ...string) (*opts, error) {
	o := &opts{g: registry{errw: errw}}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errw)
	vals := map[string]*string{"candidate": &o.cand, "candidates": &o.cands, "release-dir": &o.dir, "verdict": &o.verdict,
		"bom": &o.bom, "kit": &o.kit, "channel": &o.ch, "ref": &o.ref, "digest": &o.digest, "dest": &o.dest,
		"resume": &o.resume, "origin": &o.g.origin, "key": &o.g.key}
	for _, n := range need {
		fs.StringVar(vals[n], n, "", n)
	}
	fs.StringVar(&o.g.oras, "oras", "oras", "the oras program")
	fs.StringVar(&o.g.cosign, "cosign", "cosign", "the cosign program")
	if name == "record" {
		fs.StringVar(&o.list, "list", "", "the image list built from the candidate's commit in this run")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return nil, errors.New(usage)
	}
	for _, n := range need {
		if *vals[n] == "" {
			return nil, errors.New(usage)
		}
	}
	return o, nil
}

func staged(args []string, out, errw io.Writer) error {
	o, err := parse("staged", args, errw, "candidate", "origin", "candidates", "resume", "key")
	if err != nil {
		return err
	}
	if o.resume != "true" && o.resume != "false" {
		return errors.New(usage)
	}
	version, err := versionOf(o.cand)
	if err != nil {
		return err
	}
	if !repoRe.MatchString(o.cands) {
		return refuse("the candidates repository %q is not a repository path", o.cands)
	}
	bom := o.cands + "/catalyst-bom:" + o.cand
	_, found, err := o.g.resolve(bom)
	switch {
	case err != nil:
		return err
	case !found && o.resume == "true":
		return refuse("this resume builds nothing and fires nothing: the candidate %s was never staged (%s/%s is not at the origin), so no check passed on it before the wipe and it cannot be promoted; the environment its flight wiped stays wiped: install by hand with docs/RUNBOOKS.md section 0.7",
			o.cand, o.g.origin, bom)
	}
	list := !found
	if found {
		it := imagesItem(o.cands, "")
		d, has, err := o.g.resolve(it.cand + ":" + o.cand)
		if err != nil {
			return err
		}
		list = has && !o.g.signed(it.cand+"@"+d)
	}
	_, err = fmt.Fprintf(out, "version=%s\nbuilt=%t\nlist=%t\n", version, found, list)
	return err
}

func stage(args []string, _, errw io.Writer) error {
	o, err := parse("stage", args, errw, "candidate", "release-dir", "origin", "candidates")
	if err != nil {
		return err
	}
	version, err := versionOf(o.cand)
	if err != nil {
		return err
	}
	r, raw, bomPath, err := readRelease(o.dir)
	if err != nil {
		return err
	}
	if r.Version != version {
		return refuse("release.yaml is version %s, not %s of the candidate %s: build it with --version %s", r.Version, version, o.cand, version)
	}
	p, err := planOf(r, raw, bomPath, o.cands)
	if err != nil {
		return err
	}
	lay := filepath.Join(o.dir, "oci")
	if err := checkLayout(lay, r); err != nil {
		return err
	}
	// The last check of the layout, before the first write: a candidate once pushed is never written again.
	if _, err := kitContent(lay, r.Kit.Digest); err != nil {
		return err
	}
	listFile := filepath.Join(o.dir, "images.txt")
	list, err := os.ReadFile(listFile) // #nosec G304 -- the output folder of the release builder
	if err != nil {
		return refuse("the candidate %s has no image list: %v", o.cand, err)
	}
	if _, _, err := imageList(list, o.cand, listFile); err != nil {
		return err
	}
	if _, err := writeBom(o.dir, raw); err != nil {
		return err
	}
	listLay := filepath.Join(o.dir, "images")
	listDigest, err := writeLayout(listLay, fileBlobs("images.txt", list))
	if err != nil {
		return err
	}
	// Before the candidate, whose installation asks for them.
	if err := o.g.nodeFiles(o.dir, lay, r); err != nil {
		return err
	}
	for _, it := range p.items {
		if it == p.bom() {
			if err := o.g.publish(listLay, imagesItem(o.cands, listDigest).cand, o.cand, listDigest); err != nil {
				return err
			}
		}
		from := lay
		if it == p.bom() {
			from = filepath.Join(o.dir, "bom")
		}
		if err := o.g.publish(from, it.cand, o.cand, it.digest); err != nil {
			return err
		}
	}
	return nil
}

// nodeFiles publishes the node artifacts of r at their own path and tag and reads each back without
// a login, as a first boot does.
func (g registry) nodeFiles(dir, lay string, r release) error {
	noLogin := filepath.Join(dir, "no-login.json")
	for _, a := range r.Artifacts {
		if a.Kind != nodeArtifact {
			continue
		}
		for _, tag := range a.Tags {
			if err := g.publish(lay, a.Path, tag, a.Digest); err != nil {
				return err
			}
			if err := os.WriteFile(noLogin, []byte("{}"), 0o600); err != nil {
				return err
			}
			ref := g.origin + "/" + a.Path + ":" + tag
			b, err := exec.Command(g.oras, "resolve", ref, "--registry-config", noLogin).CombinedOutput() // #nosec G204 -- oras with a reference of release.yaml
			if got := strings.TrimSpace(string(b)); err != nil || got != a.Digest {
				say(g.errw, "::warning::release-publish: %s cannot be read without a login, so a first boot falls back to the internet for it: %q\n", ref, got)
			}
		}
	}
	return nil
}

// checkLayout refuses a layout that does not hold exactly the kit, the provider packs and the node
// artifacts of r.
func checkLayout(lay string, r release) error {
	idx, err := os.ReadFile(filepath.Join(lay, "index.json")) // #nosec G304 -- the builder's layout
	if err != nil {
		return err
	}
	var index struct{ Manifests []descriptor }
	if err := json.Unmarshal(idx, &index); err != nil {
		return fmt.Errorf("%s/index.json: %w", lay, err)
	}
	kit := r.Kit.Path + ":" + r.Version
	listed := map[string]string{kit: r.Kit.Digest}
	kinds := map[string]string{}
	for _, a := range r.Artifacts {
		tags := a.Tags
		switch {
		case a.Kind == providerPack:
			tags = []string{r.Version}
		case a.Kind != nodeArtifact:
			continue
		case len(tags) == 0:
			return refuse("release.yaml lists the node artifact %s without a tag, so no first boot finds it", a.Path)
		}
		for _, tag := range tags {
			listed[a.Path+":"+tag] = a.Digest
			kinds[a.Path+":"+tag] = strings.ReplaceAll(a.Kind, "-", " ") + " " + a.Path
		}
	}
	seen := map[string]bool{}
	for _, m := range index.Manifests {
		ref := m.Annotations[refAnnotation]
		if want, ok := listed[ref]; !ok || m.Digest != want {
			return refuse("%s/index.json holds %s@%s, which release.yaml does not list as its kit, a provider pack of version %s or a node artifact", lay, ref, m.Digest, r.Version)
		}
		seen[ref] = true
	}
	for ref, what := range kinds {
		if !seen[ref] {
			return refuse("release.yaml lists the %s, which %s/index.json does not hold", what, lay)
		}
	}
	if !seen[kit] {
		return refuse("%s/index.json does not hold the kit %s", lay, r.Kit.Path)
	}
	return nil
}

// kitContent is the path of the kit's one layer in the layout, the packed kit.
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

// readStaged reads the candidate cand from the candidates repository cands: its bill of
// materials, the release.yaml in it, and the kit and every provider pack at the tag cand.
func readStaged(g registry, cand, cands string) (plan, error) {
	version, err := versionOf(cand)
	if err != nil {
		return plan{}, err
	}
	if !repoRe.MatchString(cands) {
		return plan{}, refuse("the candidates repository %q is not a repository path", cands)
	}
	bomRef := cands + "/catalyst-bom"
	bom, found, err := g.resolve(bomRef + ":" + cand)
	switch {
	case err != nil:
		return plan{}, err
	case !found:
		return plan{}, refuse("the candidate %s is not staged: %s/%s:%s is not at the origin (its job stage did not end)", cand, g.origin, bomRef, cand)
	}
	_, raw, err := g.layer(bomRef, bom)
	if err != nil {
		return plan{}, err
	}
	r, bomPath, err := parseRelease(raw, g.origin+"/"+bomRef+"@"+bom)
	if err != nil {
		return plan{}, err
	}
	p, err := planOf(r, raw, bomPath, cands)
	if err != nil {
		return plan{}, err
	}
	switch {
	case p.bom().digest != bom:
		return plan{}, refuse("%s/%s:%s holds %s, which is not the bill of materials this command writes from its release.yaml (%s)", g.origin, bomRef, cand, bom, p.bom().digest)
	case r.Version != version:
		return plan{}, refuse("the release.yaml of %s/%s:%s is version %s, not %s of the candidate %s", g.origin, bomRef, cand, r.Version, version, cand)
	}
	for _, it := range p.items[:len(p.items)-1] {
		got, found, err := g.resolve(it.cand + ":" + cand)
		switch {
		case err != nil:
			return plan{}, err
		case !found:
			return plan{}, refuse("the %s %s/%s:%s that its bill of materials lists is not at the origin", it.kind, g.origin, it.cand, cand)
		case got != it.digest:
			return plan{}, refuse("%s/%s:%s holds %s, not %s that its bill of materials lists", g.origin, it.cand, cand, got, it.digest)
		}
	}
	if p.images, p.list, err = stagedImages(g, cand, cands); err != nil {
		return plan{}, err
	}
	if p.images == nil {
		say(g.errw, "release-publish: the candidate %s has no image list: the check before its installation builds the list itself\n", cand)
		return p, nil
	}
	if _, _, err := imageList(p.list, cand, g.origin+"/"+p.images.cand+":"+cand); err != nil {
		return plan{}, err
	}
	return p, nil
}

// readiness is what the candidates repository holds of one staged item: whether it verifies with
// the release key, and the digest at its tag sha256-<hex>.att, "" when it has no attestation.
type readiness struct {
	it     item
	signed bool
	att    string
}

// ready is true when the item verifies with the release key and is attested.
func (s readiness) ready() bool { return s.signed && s.att != "" }

// lack names the item and what it lacks.
func (s readiness) lack(origin string) string {
	_, att := sigTags(s.it.digest)
	what := fmt.Sprintf("the %s %s/%s@%s", s.it.kind, origin, s.it.cand, s.it.digest)
	noSig, noAtt := " does not verify with the release key (no signature, or one by another key)", " no attestation (no tag "+att+" beside it)"
	switch {
	case !s.signed && s.att == "":
		return what + noSig + " and has" + noAtt
	case !s.signed:
		return what + noSig
	}
	return what + " verifies with the release key but has" + noAtt
}

// readinessOf reads each item of p in the candidates repository, in the order of p.
func readinessOf(g registry, p plan) ([]readiness, error) {
	var all []readiness
	for _, it := range p.staged() {
		_, att := sigTags(it.digest)
		d, _, err := g.resolve(it.cand + ":" + att)
		if err != nil {
			return nil, err
		}
		all = append(all, readiness{it, g.signed(it.cand + "@" + it.digest), d})
	}
	return all, nil
}

// sameList refuses the unsigned image list of p when it is not the one built from the candidate's
// commit in this run, the file built names; "" names none.
func sameList(origin, cand string, p plan, built string) error {
	at := fmt.Sprintf("the image list %s/%s:%s is not signed with the release key", origin, p.images.cand, cand)
	if built == "" {
		return refuse("%s, and this command was given no list built from the commit to compare it with (-list): run release-train.yaml for the candidate, which builds that list, compares and signs", at)
	}
	want, err := os.ReadFile(built) // #nosec G304 -- the list the step before wrote
	if err != nil {
		return refuse("%s, and the list built from the commit cannot be read: %v", at, err)
	}
	const cut = "; nothing is signed: the list was changed after it was staged, or the scripts that write it have changed since. Cut a new candidate"
	if !bytes.Equal(want, p.list) {
		has, wants := strings.SplitAfter(string(p.list), "\n"), strings.SplitAfter(string(want), "\n")
		n := 0
		for n < len(has) && n < len(wants) && has[n] == wants[n] {
			n++
		}
		line := func(lines []string) string {
			if n >= len(lines) || lines[n] == "" {
				return "its end"
			}
			return strconv.Quote(lines[n])
		}
		return refuse("%s and is not the one its commit gives: line %d is %s, the commit gives %s%s", at, n+1, line(has), line(wants), cut)
	}
	if blobs := fileBlobs("images.txt", want); digestOf(blobs[len(blobs)-1]) != p.images.digest {
		return refuse("%s and its manifest %s is not the one this command writes for its lines (%s)%s", at, p.images.digest, digestOf(blobs[len(blobs)-1]), cut)
	}
	return nil
}

func record(args []string, out, errw io.Writer) error {
	o, err := parse("record", args, errw, "candidate", "origin", "candidates", "key")
	if err != nil {
		return err
	}
	p, err := readStaged(o.g, o.cand, o.cands)
	if err != nil {
		return err
	}
	states, err := readinessOf(o.g, p)
	if err != nil {
		return err
	}
	type row struct {
		Ref    string `json:"ref"`
		Digest string `json:"digest"`
	}
	rows := []row{}
	var unattested []string
	for _, s := range states {
		if s.ready() {
			continue
		}
		if p.images != nil && s.it == *p.images && !s.signed {
			if err := sameList(o.g.origin, o.cand, p, o.list); err != nil {
				return err
			}
		}
		rows = append(rows, row{o.g.origin + "/" + s.it.cand, s.it.digest})
		if s.att == "" {
			unattested = append(unattested, o.g.origin+"/"+s.it.cand+"@"+s.it.digest)
		}
		say(errw, "release-publish: %s: a leg of the job sign signs and attests it\n", s.lack(o.g.origin))
	}
	matrix, _ := json.Marshal(map[string][]row{"include": rows}) // a map of string slices always marshals
	var list []string
	for _, it := range p.staged() {
		list = append(list, o.g.origin+"/"+it.cand+":"+o.cand+"@"+it.digest)
	}
	_, err = fmt.Fprintf(out, "version=%s\nbom=%s\nkit=%s\nstaged=%s\nunsigned=%s\nunattested=%s\nsign=%t\n",
		p.r.Version, p.bom().digest, p.kit().digest, strings.Join(list, " "), matrix, strings.Join(unattested, " "), len(rows) > 0)
	return err
}

func content(args []string, out, errw io.Writer) error {
	o, err := parse("content", args, errw, "ref", "digest", "dest")
	if err != nil {
		return err
	}
	host, ref, ok := strings.Cut(o.ref, "/")
	if !ok || !strings.ContainsAny(host, ".:") && host != "localhost" || !repoRe.MatchString(ref) || !digestRe.MatchString(o.digest) {
		return refuse("%s@%s is not <host>/<repository>@sha256: and 64 hex characters", o.ref, o.digest)
	}
	o.g.origin = host
	l, b, err := o.g.layer(ref, o.digest)
	if err != nil {
		return err
	}
	name := l.Annotations[titleAnnotation]
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		name = strings.TrimPrefix(l.Digest, "sha256:")
	}
	if err := os.MkdirAll(o.dest, 0o750); err != nil {
		return err
	}
	file := filepath.Join(o.dest, name)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "sbom-source=file:%s\n", file)
	return err
}

// recorded reads the staged candidate and refuses one whose bill of materials or kit is not the
// recorded digest, or of which an artifact does not verify with the release key or has no
// attestation. It returns what it read of each item, in the order of the plan.
func recorded(o *opts) (plan, []readiness, error) {
	if !digestRe.MatchString(o.bom) || !digestRe.MatchString(o.kit) {
		return plan{}, nil, refuse("the recorded digests %q and %q are not sha256: and 64 hex characters", o.bom, o.kit)
	}
	p, err := readStaged(o.g, o.cand, o.cands)
	if err != nil {
		return plan{}, nil, err
	}
	states, err := readinessOf(o.g, p)
	if err != nil {
		return plan{}, nil, err
	}
	var not []string
	for _, c := range []struct {
		it   item
		want string
	}{{p.bom(), o.bom}, {p.kit(), o.kit}} {
		if c.it.digest != c.want {
			not = append(not, fmt.Sprintf("the %s %s/%s:%s is %s, not %s that the job stage recorded", c.it.kind, o.g.origin, c.it.cand, o.cand, c.it.digest, c.want))
		}
	}
	for _, s := range states {
		if !s.ready() {
			not = append(not, s.lack(o.g.origin))
		}
	}
	if len(not) > 0 {
		return plan{}, nil, refuse("the candidate %s cannot be promoted: %s", o.cand, strings.Join(not, "; "))
	}
	return p, states, nil
}

func check(args []string, out, errw io.Writer) error {
	o, err := parse("check", args, errw, "candidate", "origin", "candidates", "bom", "kit", "key")
	if err != nil {
		return err
	}
	p, _, err := recorded(o)
	if err != nil {
		return err
	}
	say(out, "### The candidate rc/%s as built once, before this flight: what publish promotes after a passed verdict\n\n", o.cand)
	say(out, "| artifact | in the candidates repository | digest, verified with the release key and attested |\n|---|---|---|\n")
	for _, it := range p.staged() {
		say(out, "| %s %s | %s/%s:%s | %s |\n", it.kind, it.path, o.g.origin, it.cand, o.cand, it.digest)
	}
	return nil
}

func images(args []string, out, errw io.Writer) error {
	o, err := parse("images", args, errw, "candidate", "origin", "candidates", "key", "dest")
	if err != nil {
		return err
	}
	if _, err := versionOf(o.cand); err != nil {
		return err
	}
	if !repoRe.MatchString(o.cands) {
		return refuse("the candidates repository %q is not a repository path", o.cands)
	}
	it, raw, err := stagedImages(o.g, o.cand, o.cands)
	if err != nil {
		return err
	}
	if it == nil {
		_, err = fmt.Fprintln(out, "commit=none")
		return err
	}
	if !o.g.signed(it.cand + "@" + it.digest) {
		return refuse("the image list %s/%s@%s of the candidate %s does not verify with the release key (no signature, or one by another key)", o.g.origin, it.cand, it.digest, o.cand)
	}
	commit, refs, err := imageList(raw, o.cand, o.g.origin+"/"+it.cand+"@"+it.digest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(o.dest, []byte(strings.Join(refs, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "commit=%s\n", commit)
	return err
}

func promote(args []string, out, errw io.Writer) error {
	o, err := parse("promote", args, errw, "verdict", "candidate", "origin", "candidates", "bom", "kit", "release-dir", "key")
	if err != nil {
		return err
	}
	version, err := passed(o.verdict, o.cand, errw)
	if err != nil {
		return err
	}
	p, states, err := recorded(o)
	if err != nil {
		return err
	}
	g := o.g
	// Before the first write: no version tag of this release holds another digest.
	held := map[string]bool{}
	var not []string
	for _, it := range p.items {
		got, found, err := g.resolve(it.path + ":" + version)
		switch {
		case err != nil:
			return err
		case found && got != it.digest:
			not = append(not, fmt.Sprintf("%s/%s:%s holds %s, not %s of the candidate %s", g.origin, it.path, version, got, it.digest, o.cand))
		}
		held[it.path] = found
	}
	if len(not) > 0 {
		return refuse("nothing is promoted, because a published version never changes: %s", strings.Join(not, "; "))
	}
	for i, it := range p.items {
		at := it.path + "@" + it.digest
		sig, att := sigTags(it.digest)
		// recorded refused an item without attestation: want is the digest of the candidate's.
		want := states[i].att
		if held[it.path] && g.signed(at) {
			got, _, err := g.resolve(it.path + ":" + att)
			if err != nil {
				return err
			}
			if got == want {
				say(out, "%s/%s:%s holds %s already, verified with the release key, with its attestation\n", g.origin, it.path, version, it.digest)
				continue
			}
		}
		if !held[it.path] {
			if err := g.write("cp", g.origin+"/"+it.cand+"@"+it.digest, g.origin+"/"+it.path); err != nil {
				return err
			}
		}
		for _, tag := range []string{sig, att} {
			if err := g.write("cp", g.origin+"/"+it.cand+":"+tag, g.origin+"/"+it.path+":"+tag); err != nil {
				return err
			}
		}
		if _, found, err := g.resolve(at); err != nil || !found || !g.signed(at) {
			return errors.Join(err, refuse("the %s %s/%s is not there after the copy, or does not verify there with the release key: its version tag %s is not set", it.kind, g.origin, at, version))
		}
		if got, _, err := g.resolve(it.path + ":" + att); err != nil || got != want {
			return errors.Join(err, refuse("the attestation of the %s %s/%s is not there after the copy: %s/%s:%s holds %q, not %s of the candidates repository; its version tag %s is not set",
				it.kind, g.origin, at, g.origin, it.path, att, got, want, version))
		}
		if !held[it.path] {
			if err := g.write("tag", g.origin+"/"+at, version); err != nil {
				return err
			}
			if got, _, err := g.resolve(it.path + ":" + version); err != nil || got != it.digest {
				return errors.Join(err, refuse("%s/%s:%s holds %q after the tag, not %s", g.origin, it.path, version, got, it.digest))
			}
		}
		say(out, "%s/%s:%s promoted from %s/%s:%s, %s, verified with the release key, with its attestation\n", g.origin, it.path, version, g.origin, it.cand, o.cand, it.digest)
	}
	if err := os.MkdirAll(o.dir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(o.dir, "release.yaml"), p.raw, 0o600)
}

func channel(args []string, out, errw io.Writer) error {
	o, err := parse("channel", args, errw, "release-dir", "origin", "channel", "key")
	if err != nil {
		return err
	}
	g, ch := o.g, o.ch
	r, raw, bomPath, err := readRelease(o.dir)
	if err != nil {
		return err
	}
	if r.Channel != ch {
		return refuse("release.yaml names the channel %q, not %q", r.Channel, ch)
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
		return refuse("the channel %s stays where it was, because %d of %d artifacts are at %s and: %s", ch, len(r.Artifacts)-missing, len(r.Artifacts), g.origin, strings.Join(not, "; "))
	}
	for i, m := range moves {
		if err := g.move(out, m.path, m.digest, ch, r.Version); err != nil {
			if i == 0 {
				return err
			}
			// The kit's tag holds this release and the bill of materials' does not: say so, never silently.
			return refuse("the channel %s is apart: %s/%s:%s holds %s of version %s and %s/%s:%s does not (%v); run the step again: it reads both tags back and moves only the one behind",
				ch, g.origin, moves[0].path, ch, moves[0].digest, r.Version, g.origin, m.path, ch, err)
		}
	}
	return nil
}

// move sets the tag ch of p to digest unless it holds it, and reads it back.
func (g registry) move(out io.Writer, p, digest, ch, version string) error {
	ref := p + ":" + ch
	got, found, err := g.resolve(ref)
	if err != nil {
		return err
	}
	if found && got == digest {
		say(out, "%s/%s holds %s (version %s) already\n", g.origin, ref, digest, version)
		return nil
	}
	if err := g.write("tag", g.origin+"/"+p+"@"+digest, ch); err != nil {
		return err
	}
	if got, _, err = g.resolve(ref); err != nil || got != digest {
		return errors.Join(err, refuse("%s/%s holds %q after the tag, not %s", g.origin, ref, got, digest))
	}
	say(out, "%s/%s moved to %s (version %s)\n", g.origin, ref, digest, version)
	return nil
}
