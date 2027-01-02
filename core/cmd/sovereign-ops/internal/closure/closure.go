// Package closure is the subcommand closure-copy of sovereign-ops: the copy
// of a signed release, by digest, from the registry a Sovereign was installed
// from (--from, the origin) into its own registry (--to).
//
// It reads the bill of materials <release path>/catalyst-bom at the tag
// --version, else --channel, and verifies its signature with the release key
// (the variable RELEASE_PUBLIC_KEY_B64) before it reads a byte of
// release.yaml; then the signature of the kit artifact the bill names. Each
// is the cosign signature at the tag sha256-<hex>.sig beside it, checked in
// this process: no transparency log is asked. An unsigned bill or kit, or one
// whose signature does not verify with the key, is refused before anything
// is written.
//
// --candidate <id> with --candidate-kit <address> copies a release the release
// train has not promoted yet. The train stages the bill, the kit and the
// provider packs beside each other, under the id and without a version tag;
// every other artifact is at its release path from the cut on. So those three
// are read beside the kit, the bill at the tag <id>, and must be of the release
// --version and verify with the same key. On --to they are written at the
// release paths with the version tag, as those of a promoted release are, and
// nothing is written where they are read. A --candidate that is not the id of a
// candidate (a version, or empty) names a promoted release and changes nothing.
//
// The kit's address is the whole place, its scheme and host too: a parent may
// hand on the kit through a proxy of its own registry, which knows the staged
// three and not the paths of the rest, so the rest is read where it always is.
// The kit's registry is trusted no more than --from: the key and the digests
// judge what either answers.
//
// The release lists artifacts of other registries too, by the path the
// Sovereign's own registry serves them at. With --proxy-projects and --xpkg-path
// (contract C5: REGISTRY_PROXY_PROJECTS_JSON, REGISTRY_PATH_XPKG) each is read at
// its own registry, under its name there (type sources), and never through a
// project of the registry the Sovereign was created from: the copy needs the
// public origins, not that registry's cache, and leaves nothing in it. A registry
// may have more than one place (--public-origins; docker.io has two): the next is
// asked for what one refuses, throttles, does not hold or answers with other
// content, and an artifact that no place hands out is named with the answer of
// each. An artifact of a registry without a project is read at the host the
// signed release records for it (release.Artifact.Source), and one whose source
// nothing names is refused by name, unless --to has it. Without --proxy-projects
// every artifact but a candidate's three is read from --from at its path.
//
// With --platforms an image of another registry is copied for those platforms
// only, unless it must stay whole (platforms.go says when and how such an image
// is stored, pulled and checked). Without it every platform is copied.
//
// The hosts it dials are --from, --to, the kit's, the public places and the
// recorded sources, and the addresses those name:
// the token service of a Bearer challenge, the target of a redirect of a
// read, the upload address of a write; with --pack-repo, that Gitea. No proxy
// of the environment is used and TLS verification is never turned off: a
// certificate that neither the system's authorities nor --from-ca (for every
// registry it reads) or --to-ca trust is refused at once, without a retry,
// and an https registry is never followed to an address that is not https.
//
// Then it copies every artifact release.yaml lists, the kit and, last, the
// bill itself: <source>/<path>@<digest> to <to>/<path>@<digest>, never by tag. An artifact whose digest is
// on --to already is not read again. Every byte read must be of the digest that
// names it, or the artifact is refused (a tampered artifact is never written).
// Beside each artifact it
// copies the cosign attachments the origin holds for that digest (the tags
// sha256-<hex>.sig, .att and .sbom), for an image of several platforms also those
// of each platform's manifest, then sets the tags release.yaml lists. An image of
// which the release key signed one platform must hold the signature and the bill of
// materials of each, or it is refused (attachments.go).
// A tag on --to that holds another digest is refused: a tag of a release
// never moves; only an image's tag moves between the whole image and a cut of
// it for some platforms. Eight artifacts are copied at once; a transient failure
// (no answer, HTTP 408, 429 or 5xx) is tried again after growing pauses, or when
// the registry says, until an hour after the start (places.go), then the run fails counting the artifacts that were not copied by project and cause and naming
// each (many of them in the log only), and the bill is not copied, so a
// registry that holds catalyst-bom:<version> holds the whole release. A run
// again copies only what is missing and gives the same result.
//
// --capabilities <NAME>=<value>,... names the switches of the Sovereign and their
// values (release.ParseCapabilities). An image that release.yaml lists for
// switches that are all off there is left out, of the copy and of the check, and
// named in the evidence. Everything else is copied: an image of no switch, of one
// that is on, and of one the flag does not name. Without the flag nothing is left
// out. The bill is copied as it is signed, so the same command with a switch on
// fetches later what is missing.
//
// Then it checks on --to that every digest is there, that each listed tag
// holds its digest, that the bill and the kit verify there with the key, and that
// no image lacks the signature or the bill of materials of one of its platforms.
// --verify-only does only that check, reading the bill from --to, and writes
// nothing.
//
// --pack-repo <git address> then pushes the release's provider packs, each
// under infra/providers/<pack>, as the tag v<version> of that Git repository,
// creating the repository when it is absent and doing nothing when the tag
// exists. --pack-path names the Sovereign's own pack; it is needed when the
// release lists more than one. --set-channel <c> moves the
// tag <c> of catalyst-kit and, last, of catalyst-bom on --to to this release,
// only when release.yaml names the channel <c>.
//
// --list-charts <file> stops after the two signatures verify: it writes the
// chart pins of the release ("<chart>\t<tag>" per line, sorted) to <file> and
// copies nothing. The cutover's harbor-prewarm reads its candidate release this way.
package closure

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// Options is one run of closure-copy.
type Options struct {
	Version, Channel string     // the tag of the bill of materials: Version when it is set, else Channel
	From, To         *registry  // the origin (nil with VerifyOnly) and the Sovereign's registry
	ReleasePath      string     // REGISTRY_PATH_RELEASE: catalyst-bom lies at <ReleasePath>/catalyst-bom
	Sources          *sources   // nil: every artifact but a candidate's three is read from From
	Candidate        *candidate // nil: the release is read below ReleasePath, else its bill, kit and packs where they are staged
	Key              crypto.PublicKey
	VerifyOnly       bool
	Capabilities     map[string]bool // the Sovereign's switches; a capability without one counts as on (release.Artifact.Needed)
	SetChannel       string
	ListCharts       string    // a file: write the chart pins of the release there and copy nothing
	Pack             *packRepo // nil without --pack-repo
	Workers          int       // artifacts copied at once
	TempDir          string    // where a blob is held between its read and its write
	Log              io.Writer
	Platforms        map[string]bool // <os>/<architecture> an image of another registry is copied for; empty: all
	Whole            map[string]bool // the digests of images that are copied whole all the same
	Nodes            map[string]bool // <os>/<architecture> of the nodes that pull from To: what an image may not lack
	WholeOut         string          // a file: write the digests of the images that --to holds whole there

	named func() (map[string]bool, error) // the digests the release's charts, packs and kit name, read once
	until time.Time                       // no pause of the copy ends later
	large chan struct{}                   // held while a blob over largeBlob lies in TempDir
	// holds one for each artifact that is copied at this moment, up to Workers
	working chan struct{}
}

// largeBlob is the size above which one blob alone lies in TempDir, so the room
// it needs is one large layer and seven small ones, not eight large.
const largeBlob = 256 << 20

// item is one artifact of the closure. src: where it is read (closureOf);
// unknown: why there is no such place; public: src is not --from but the
// artifact's own registry. signed: it must carry a signature that verifies with
// the release key (the bill and the kit).
type item struct {
	release.Artifact
	src     places
	unknown error
	public  bool
	signed  bool
}

func (it item) String() string { return it.Path + "@" + it.Digest }

// Run runs closure-copy and returns its evidence.
func Run(ctx context.Context, o Options) ([]string, error) {
	o.Log = shared(o.Log)
	src := o.billSource()
	bomRepo := o.ReleasePath + "/catalyst-bom"
	rel, bomDigest, err := o.readRelease(ctx, src)
	if err != nil {
		return nil, err
	}
	if o.ListCharts != "" {
		n, err := listCharts(rel, o.ListCharts)
		if err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("release %s (channel %s): %s/%s@%s and the kit verify with the release key; %d chart pins written to %s, nothing copied",
			rel.Version, rel.Channel, src, o.at(bomRepo), bomDigest, n, o.ListCharts)}, nil
	}
	left := o.leaveOut(rel)
	items := o.closureOf(rel, bomRepo, bomDigest)
	o.until, o.large = boundClock().Add(retryBound), make(chan struct{}, 1)
	o.named = sync.OnceValues(func() (map[string]bool, error) { return o.namedDigests(ctx, items) })
	ev := []string{fmt.Sprintf("release %s (channel %s): %s/%s@%s and the kit %s@%s verify with the release key; %d artifacts",
		rel.Version, rel.Channel, src, o.at(bomRepo), bomDigest, o.at(rel.Kit.Path), rel.Kit.Digest, len(items))}
	for _, a := range left {
		ev = append(ev, fmt.Sprintf("left out, %s is off: %s@%s", strings.Join(a.Capabilities, " and "), a.Path, a.Digest))
	}
	if !o.VerifyOnly {
		e, err := o.copyAll(ctx, items)
		ev = append(ev, e+o.notReached())
		if err != nil {
			return ev, err
		}
	}
	some, err := o.verifyAll(ctx, items)
	if err != nil {
		return ev, err
	}
	ev = append(ev, fmt.Sprintf("on %s: all %d digests are present, every listed tag holds its digest, catalyst-bom and catalyst-kit verify with the release key%s", o.To, len(items), some))
	if o.Pack != nil {
		copied := o
		copied.Candidate = nil // pushPack reads --to, where the packs are at their release paths
		e, err := copied.pushPack(ctx, rel)
		if err != nil {
			return ev, err
		}
		ev = append(ev, e)
	}
	if o.SetChannel != "" {
		kit, bom := items[len(items)-2], items[len(items)-1]
		for _, it := range []item{kit, bom} {
			if err := o.tag(ctx, it.Path, o.SetChannel, it.Digest, it.Digest, true); err != nil {
				return ev, err
			}
		}
		ev = append(ev, fmt.Sprintf("channel %s on %s: catalyst-kit and, last, catalyst-bom are at the release %s", o.SetChannel, o.To, rel.Version))
	}
	return ev, nil
}

// readRelease reads the bill of materials at the tag of the run (Version,
// else Channel) on src, refuses a bill that is not of that version or
// channel, or not of the channel SetChannel names, and verifies the signature
// of the kit the bill names. It returns the release and the bill's digest and
// writes nothing.
func (o Options) readRelease(ctx context.Context, src *registry) (*release.Release, string, error) {
	tag := o.Version
	if tag == "" {
		tag = o.Channel
	}
	if o.Candidate != nil {
		tag = o.Candidate.id
	}
	bomRepo := o.at(o.ReleasePath + "/catalyst-bom")
	rel, bomDigest, err := readBom(ctx, src, bomRepo, tag, o.Key)
	if err != nil {
		return nil, "", err
	}
	switch {
	case o.Version != "" && rel.Version != o.Version:
		return nil, "", fmt.Errorf("%s/%s:%s holds the release %s, not %s: refused", src, bomRepo, tag, rel.Version, o.Version)
	case o.Version == "" && rel.Channel != o.Channel:
		return nil, "", fmt.Errorf("%s/%s:%s holds a release of the channel %s: refused", src, bomRepo, tag, rel.Channel)
	case o.SetChannel != "" && rel.Channel != o.SetChannel:
		return nil, "", fmt.Errorf("--set-channel %s: the release %s is of the channel %s, so the channel tag %s is not moved to it: refused", o.SetChannel, rel.Version, rel.Channel, o.SetChannel)
	}
	if err := verifySigned(ctx, src, o.at(rel.Kit.Path), rel.Kit.Digest, o.Key); err != nil {
		return nil, "", err
	}
	return rel, bomDigest, nil
}

// candidate is a release the release train has staged and not promoted: its
// artifacts lie below repo, apart from the releases, and its bill of materials
// has the tag id. The bill is the one of the later release, byte for byte, so
// it names the release paths and its version is not a tag anywhere yet.
// reg is the registry of repo, set for a copy: --from, or the one the kit's
// address names.
type candidate struct {
	repo, id string
	reg      *registry
}

// billSource is the registry that holds the bill and the kit, and a candidate's packs.
func (o Options) billSource() *registry {
	switch {
	case o.VerifyOnly:
		return o.To
	case o.Candidate != nil && o.Candidate.reg != nil:
		return o.Candidate.reg
	}
	return o.From
}

// readFrom names in one line where the copy reads.
func (o Options) readFrom(items []item) string {
	var more, other []string
	if o.Candidate != nil {
		more = append(more, fmt.Sprintf("catalyst-bom, catalyst-kit and the provider packs from %s/%s", o.billSource(), o.Candidate.repo))
	}
	for _, it := range items {
		for _, p := range it.src {
			if p.reg != o.From && p.reg != o.billSource() {
				other = append(other, p.reg.String())
			}
		}
	}
	if other = uniq(other); len(other) > 0 {
		more = append(more, "artifacts of other registries from "+strings.Join(other, ", "))
	}
	if len(more) == 0 {
		return o.From.String()
	}
	return fmt.Sprintf("%s (%s)", o.From, strings.Join(more, "; "))
}

// at is the repository that holds the bill, the kit or the provider pack that a
// bill of materials names at p: p itself, or for a candidate the place the
// release train stages it at (planOf and candOf in
// tools/guards/cmd/release-publish). Nothing else of a candidate is staged.
func (o Options) at(p string) string {
	if o.Candidate == nil {
		return p
	}
	for _, root := range []string{o.ReleasePath, path.Dir(o.ReleasePath)} {
		if rest, ok := strings.CutPrefix(p, root+"/"); ok {
			return o.Candidate.repo + "/" + rest
		}
	}
	return p
}

// ErrNoRelease marks a read whose tag of the bill of materials does not exist
// on the registry: no release is there. Every other failed read, a bill that
// exists but cannot be read or verified, is another error.
var ErrNoRelease = errors.New("does not exist")

// readBom reads repo:tag on r, verifies its signature with key and parses
// its one layer, release.yaml.
func readBom(ctx context.Context, r *registry, repo, tag string, key crypto.PublicKey) (*release.Release, string, error) {
	b, _, d, err := r.manifest(ctx, repo, tag)
	if errors.Is(err, errNotFound) {
		return nil, "", fmt.Errorf("%s/%s:%s %w: the release is not on %s", r, repo, tag, ErrNoRelease, r)
	}
	if err != nil {
		return nil, "", err
	}
	if err := verifySigned(ctx, r, repo, d, key); err != nil {
		return nil, "", err
	}
	var m struct {
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.Layers) != 1 || !digestRe.MatchString(m.Layers[0].Digest) {
		return nil, "", fmt.Errorf("%s/%s@%s is not a bill of materials: it must hold one layer, release.yaml", r, repo, d)
	}
	y, err := r.blobBytes(ctx, repo, m.Layers[0].Digest)
	if err != nil {
		return nil, "", err
	}
	rel, err := release.Parse(y)
	if err != nil {
		return nil, "", fmt.Errorf("%s/%s@%s: %w", r, repo, d, err)
	}
	return rel, d, nil
}

// listCharts writes one line "<chart>\t<tag>" for every tag of every artifact
// of kind chart the release lists (the chart is the last element of its path),
// sorted, to file, and returns how many lines it wrote. It is the release's
// answer to "which chart versions does this release run", which the settled-
// roll pre-flight of harbor-prewarm reads for its delivery repair.
func listCharts(rel *release.Release, file string) (int, error) {
	var lines []string
	for _, a := range rel.Artifacts {
		if a.Kind != release.KindChart {
			continue
		}
		name := a.Path[strings.LastIndex(a.Path, "/")+1:]
		for _, t := range a.Tags {
			lines = append(lines, name+"\t"+t)
		}
	}
	sort.Strings(lines)
	lines = uniq(lines)
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		return 0, fmt.Errorf("--list-charts: %w", err)
	}
	return len(lines), nil
}

// leaveOut takes the images of the capabilities that are off out of rel and
// returns them.
func (o Options) leaveOut(rel *release.Release) []release.Artifact {
	var keep, left []release.Artifact
	for _, a := range rel.Artifacts {
		if a.Needed(o.Capabilities) {
			keep = append(keep, a)
		} else {
			left = append(left, a)
		}
	}
	rel.Artifacts = keep
	return left
}

// closureOf lists what the copy writes: every artifact once, then the kit,
// then the bill of materials last. The kit and the bill carry the version
// tag and must be signed.
func (o Options) closureOf(rel *release.Release, bomRepo, bomDigest string) []item {
	kitTags := []string{rel.Version}
	out := []item{}
	for _, a := range rel.Artifacts { // each path and digest once: release.Validate
		if a.Path == rel.Kit.Path && a.Digest == rel.Kit.Digest {
			kitTags = append(kitTags, a.Tags...)
			continue
		}
		it := item{Artifact: a}
		it.Tags = uniq(a.Tags)
		switch {
		case o.VerifyOnly: // nothing is read but on --to
		case a.Kind == release.KindProviderPack:
			it.src = places{{o.billSource(), o.at(a.Path)}}
		default:
			it.src, it.public, it.unknown = o.Sources.of(a, o.From, o.ReleasePath)
		}
		out = append(out, it)
	}
	return append(out,
		item{Artifact: release.Artifact{Path: rel.Kit.Path, Digest: rel.Kit.Digest, Tags: uniq(kitTags)}, src: places{{o.billSource(), o.at(rel.Kit.Path)}}, signed: true},
		item{Artifact: release.Artifact{Path: bomRepo, Digest: bomDigest, Tags: []string{rel.Version}}, src: places{{o.billSource(), o.at(bomRepo)}}, signed: true})
}

func uniq(in []string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// result is what became of one item.
type result struct {
	copied bool
	atts   int    // the attachments it carries
	as     string // the digest --to holds it as: its own, or that of a cut index
	err    error
}

// copyAll copies the images last, for the other artifacts say which of them
// must stay whole (named), then, when all succeeded, the bill of materials. With
// --platforms the images wait for the others to succeed.
func (o Options) copyAll(ctx context.Context, items []item) (string, error) {
	body, bom := items[:len(items)-1], items[len(items)-1]
	res := make([]result, len(body))
	var images, others []int
	for i, it := range body {
		if it.Kind == release.KindImage {
			images = append(images, i)
		} else {
			others = append(others, i)
		}
	}
	o.copyEach(ctx, body, others, res)
	if len(o.Platforms) > 0 && slices.ContainsFunc(res, func(r result) bool { return r.err != nil }) {
		o.logf("closure-copy: the images are not copied: which of them must be whole is read from the artifacts that failed")
	} else {
		o.copyEach(ctx, body, images, res)
	}
	copied, atts, cuts := 0, 0, 0
	var failed []error
	var whole []string
	for i, r := range res {
		if r.err != nil {
			failed = append(failed, missed{body[i].Path, fmt.Errorf("%s: %w", body[i], r.err)})
			o.logf("closure-copy: not copied: %v", failed[len(failed)-1])
			continue
		}
		if r.copied {
			copied++
		}
		atts += r.atts
		switch {
		case body[i].Kind != release.KindImage:
		case r.as != body[i].Digest:
			cuts++
		default:
			whole = append(whole, body[i].Digest)
		}
	}
	if len(failed) > 0 {
		return fmt.Sprintf("copied %d, failed %d of %d artifacts: %s", copied, len(failed), len(items), grouped(failed)), failedArtifacts(
			fmt.Sprintf("%d of %d artifacts were not copied from %s to %s, so catalyst-bom was not copied", len(failed), len(items), o.readFrom(items), o.To), failed)
	}
	last := o.tryCopy(ctx, bom)
	if last.err != nil {
		return fmt.Sprintf("copied %d of %d artifacts; catalyst-bom failed", copied, len(items)), fmt.Errorf("%s: %w", bom, last.err)
	}
	if last.copied {
		copied++
	}
	atts += last.atts
	if o.WholeOut != "" {
		if err := os.WriteFile(o.WholeOut, []byte(strings.Join(whole, "\n")+"\n"), 0o600); err != nil {
			return "", fmt.Errorf("--whole-out: %w", err)
		}
	}
	some := ""
	if cuts > 0 {
		some = fmt.Sprintf(", %d images are held for a part of their platforms", cuts)
	}
	return fmt.Sprintf("from %s to %s: %d artifacts copied by digest, %d were present already, %d signature attachments carried%s",
		o.readFrom(items), o.To, copied, len(items)-copied, atts, some), nil
}

// copyEach copies the items of body at the places which, Workers at a time. An
// item that pauses holds none of them up.
func (o Options) copyEach(ctx context.Context, body []item, which []int, res []result) {
	o.working = make(chan struct{}, max(o.Workers, 1))
	var wg sync.WaitGroup
	for _, i := range which {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i] = o.tryCopy(ctx, body[i])
		}()
	}
	wg.Wait()
}

// tryCopy copies one item, tried until the bound of the copy while a further try
// may end otherwise, with a pause before each.
func (o Options) tryCopy(ctx context.Context, it item) result {
	for n := 1; ; n++ {
		if o.working != nil {
			o.working <- struct{}{}
		}
		r := o.copyOne(ctx, it)
		if o.working != nil {
			<-o.working
		}
		if r.err == nil || !again(r.err) || ctx.Err() != nil {
			return r
		}
		o.logf("closure-copy: %s: attempt %d failed: %v", it, n, r.err)
		if !o.pause(ctx, n, it.src) {
			return r
		}
	}
}

func (o Options) copyOne(ctx context.Context, it item) result {
	as, err := o.held(ctx, it)
	if err != nil {
		return result{err: err}
	}
	present, whole := as != "", false
	if present && it.unknown == nil && it.Kind == release.KindImage {
		// An index that lost a manifest here is written again, in the form it has.
		if _, err := o.complete(ctx, it, as); errors.Is(err, errNotFound) {
			o.logf("closure-copy: %s is copied again: %v", it, err)
			present, whole = false, as == it.Digest
		} else if err != nil {
			return result{err: err}
		}
	}
	if it.unknown != nil {
		if !present {
			return result{err: it.unknown}
		}
		o.logf("closure-copy: %s is present; its signature attachments are not looked for: %v", it, it.unknown)
	} else if !present {
		if as, err = o.bring(ctx, it, whole); err != nil {
			return result{err: err}
		}
		if as == it.Digest {
			o.logf("closure-copy: copied %s", it)
		} else {
			o.logf("closure-copy: copied %s for %s as %s, without the signature attachments of the whole image", it, platformList(o.Platforms), as)
		}
	}
	atts := 0
	if it.unknown == nil {
		if atts, err = o.carryAll(ctx, it, as); err != nil {
			return result{err: err}
		}
	}
	for _, t := range it.Tags {
		if err := o.tag(ctx, it.Path, t, as, it.Digest, false); err != nil {
			return result{err: err}
		}
	}
	return result{copied: !present, atts: atts, as: as}
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// copyManifest copies the manifest d of src to repo@d of --to, with everything it
// names: the manifests of an index, the config and layers of a manifest. Each
// is skipped when --to has it, and the manifest is written last, so a manifest
// on --to is whole.
func (o Options) copyManifest(ctx context.Context, src places, repo, d string) error {
	if ok, err := o.To.has(ctx, "manifests", repo, d); err != nil || ok {
		return err
	}
	b, mt, err := o.manifest(ctx, src, d)
	if err != nil {
		return err
	}
	return o.write(ctx, src, repo, d, mt, b)
}

// write writes the manifest b of digest d to repo of --to, after everything it names.
func (o Options) write(ctx context.Context, src places, repo, d, mt string, b []byte) error {
	var m struct {
		Manifests []descriptor `json:"manifests"`
		Config    *descriptor  `json:"config"`
		Layers    []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("%s@%s is not a manifest: %w", src[0], d, err)
	}
	for _, c := range m.Manifests {
		if !digestRe.MatchString(c.Digest) {
			return fmt.Errorf("%s@%s names the manifest %q, not a sha256 digest", src[0], d, c.Digest)
		}
		if err := o.copyManifest(ctx, src, repo, c.Digest); err != nil {
			return err
		}
	}
	blobs := m.Layers
	if m.Config != nil {
		blobs = append([]descriptor{*m.Config}, blobs...)
	}
	for _, bl := range blobs {
		if strings.Contains(bl.MediaType, "nondistributable") || strings.Contains(bl.MediaType, "foreign") {
			continue // a layer a registry never holds; the node reads it from where the manifest says
		}
		if !digestRe.MatchString(bl.Digest) {
			return fmt.Errorf("%s@%s names the blob %q, not a sha256 digest", src[0], d, bl.Digest)
		}
		if err := o.copyBlob(ctx, src, repo, bl); err != nil {
			return err
		}
	}
	return o.To.putManifest(ctx, repo, d, mt, b)
}

func (o Options) copyBlob(ctx context.Context, src places, repo string, bl descriptor) error {
	d := bl.Digest
	if ok, err := o.To.has(ctx, "blobs", repo, d); err != nil || ok {
		return err
	}
	if bl.Size > largeBlob && o.large != nil {
		select {
		case o.large <- struct{}{}:
			defer func() { <-o.large }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var p string
	if err := o.ask(ctx, src, func(at place) (err error) {
		p, err = at.reg.fetchBlob(ctx, at.repo, d, o.TempDir)
		return err
	}); err != nil {
		return err
	}
	defer func() { _ = os.Remove(p) }()
	return o.To.pushBlob(ctx, repo, d, p)
}

// tag makes repo:t on --to hold d, for the artifact of the digest whole (d
// itself, or d is a cut of it). A tag that holds another digest is refused
// unless move is set (an attachment, the channel) or it holds another form of
// the same artifact: a cut that is not enough any more.
func (o Options) tag(ctx context.Context, repo, t, d, whole string, move bool) error {
	held, _, cur, err := o.To.manifest(ctx, repo, t)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if cur == d {
		return nil
	}
	if _, keep := cutOf(held, whole); cur != "" && !move && keep == nil {
		return fmt.Errorf("%s/%s:%s holds %s, not %s: refused, a tag of a release never moves", o.To, repo, t, cur, d)
	}
	b, mt, _, err := o.To.manifest(ctx, repo, d)
	if err != nil {
		return err
	}
	return o.To.putManifest(ctx, repo, t, mt, b)
}

// verifyAll holds that --to has every item by digest, an image with every
// manifest its index lists, every listed tag at its digest, the signed items'
// signatures, and for an image whose platforms the release key signed the signature
// and the bill of materials of each (provable). An image may be there as a cut of its index instead, proven against
// the bill's digest and with the platforms of --node-platforms that the release
// has it for. It names every miss, and returns what it says of the cuts and of these signatures.
func (o Options) verifyAll(ctx context.Context, items []item) (string, error) {
	var bad []error
	cuts := map[string]int{} // how many images are held for which platforms alone
	var proof provable
	for _, it := range items {
		miss := func(err error) {
			bad = append(bad, missed{it.Path, err})
			o.logf("closure-copy: not whole on %s: %v", o.To, err)
		}
		as, err := o.held(ctx, it)
		var index []byte
		if err == nil && as != "" && it.Kind == release.KindImage {
			index, err = o.complete(ctx, it, as)
		}
		if err != nil {
			miss(fmt.Errorf("%s: %w", it, err))
			continue
		}
		if as == "" {
			miss(o.miss(ctx, it))
			continue
		}
		if as != it.Digest {
			cuts[platformsIn(index)]++
		}
		if err := proof.judge(ctx, o, it, index); err != nil {
			miss(fmt.Errorf("%s: %w", it, err))
		}
		for _, t := range it.Tags {
			if d, err := o.To.tagDigest(ctx, it.Path, t); err != nil {
				miss(fmt.Errorf("%s:%s does not hold %s (holds %q, %w)", it.Path, t, as, d, err))
			} else if d != as {
				miss(fmt.Errorf("%s:%s does not hold %s (holds %q, <nil>)", it.Path, t, as, d))
			}
		}
		if it.signed {
			if err := verifySigned(ctx, o.To, it.Path, it.Digest, o.Key); err != nil {
				miss(err)
			}
		}
	}
	if len(bad) > 0 {
		return "", failedArtifacts(fmt.Sprintf("the release is not whole on %s: %d of %d artifacts fail", o.To, len(bad), len(items)), bad)
	}
	var some []string
	for p, n := range cuts {
		some = append(some, fmt.Sprintf("; %d images are held for %s alone", n, p))
	}
	slices.Sort(some)
	return strings.Join(some, "") + proof.String(), nil
}

// complete holds that --to has the index as of it, whole or cut, and each manifest it lists, and returns it.
func (o Options) complete(ctx context.Context, it item, as string) ([]byte, error) {
	b, _, _, err := o.To.manifest(ctx, it.Path, as)
	if err != nil {
		return nil, err
	}
	for _, c := range childrenOf(b) {
		if ok, err := o.To.has(ctx, "manifests", it.Path, c.Digest); err != nil {
			return nil, err
		} else if !ok {
			return nil, &absent{it.Path + "@" + c.Digest}
		}
	}
	return b, nil
}

// failedArtifacts is the one rule for a run whose artifacts failed, at the copy or at the check: its
// text is head, then the refused causes (tampered, unsigned, absent, a certificate not trusted, a login
// refused), then those without an answer (none, HTTP 408, 429, 5xx), each in the order of the release.
// Of more than namedFailures causes it counts them by project and cause and names the first alone.
// Its chain joins the refused causes, or all when none is refused: the run is transient (exit code 75)
// only when every cause is, else it exits 1.
func failedArtifacts(head string, causes []error) error {
	var refused, transient []error
	for _, c := range causes {
		if errors.Is(c, ops.ErrTransient) {
			transient = append(transient, c)
		} else {
			refused = append(refused, c)
		}
	}
	f, sep := &failure{head, errors.Join(refused...)}, ": "
	if len(refused) == 0 {
		f.chain = errors.Join(transient...)
	}
	named := append(refused, transient...)
	if len(named) > namedFailures {
		f.text, named = head+": "+grouped(named), named[:1]
		sep = "; the log names each, the first is "
	}
	for _, c := range named {
		f.text, sep = f.text+sep+c.Error(), "; "
	}
	return f
}

// absent is an artifact the Sovereign's registry does not hold at the check.
type absent struct{ what string }

func (e *absent) Error() string { return e.what + " is absent" }
func (e *absent) Unwrap() error { return errNotFound }

// failure: its text is what failed, its chain holds the causes the run is judged by.
type failure struct {
	text  string
	chain error
}

func (e *failure) Error() string { return e.text }
func (e *failure) Unwrap() error { return e.chain }

// lines is a log that the workers of a copy write to at the same time.
type lines struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// shared makes w safe for several writers; nil stays nil.
func shared(w io.Writer) io.Writer {
	if _, ok := w.(*lines); ok || w == nil {
		return w
	}
	return &lines{w: w}
}

func (o Options) logf(format string, args ...interface{}) {
	if o.Log != nil {
		_, _ = fmt.Fprintf(o.Log, format+"\n", args...)
	}
}
