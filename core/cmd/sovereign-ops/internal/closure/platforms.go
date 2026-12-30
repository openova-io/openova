package closure

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// With --platforms an image of another registry is copied for the platforms
// the Sovereign's nodes have. A registry stores an index only when it holds
// every manifest the index names, so an index without its other platforms has a
// digest of its own: it lists the wanted manifests, each whole and under its own
// digest, and carries the index of the release, byte for byte, in the
// annotation indexAnnotation. Anyone can so hold it against the signed bill:
// the annotation's bytes are of the digest the bill names, and the same cut of
// them gives the same bytes again (cutOf).
//
// Such an image is pulled by its tags. The digest of the release's own index
// does not name it, so an image stays whole when that digest may be asked for or
// must stay the one digest of its reference: when a chart, a provider pack or
// the kit of the release names it, when it has no tag, and when --whole lists
// it (what nodes and containers hold already).

// indexAnnotation holds the index of the release, base64, in the cut one.
const indexAnnotation = "io.openova.release.index"

// platformRe is one element of --platforms.
var platformRe = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)

// platformsOf reads the value s of flag: <os>/<architecture>, comma separated.
func platformsOf(flag, s string) (map[string]bool, error) {
	if s == "" {
		return nil, nil
	}
	out := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		if !platformRe.MatchString(p) {
			return nil, fmt.Errorf("%s: %q is not <os>/<architecture>", flag, p)
		}
		out[p] = true
	}
	return out, nil
}

// digestsIn reads the file of --whole: every sha256 digest in its text.
func digestsIn(file string) (map[string]bool, error) {
	out := map[string]bool{}
	if file == "" {
		return out, nil
	}
	b, err := os.ReadFile(file) // #nosec G304 -- the list the step wrote
	if err != nil {
		return nil, fmt.Errorf("--whole: %w", err)
	}
	for _, h := range hexRe.FindAllString(string(b), -1) {
		out["sha256:"+h] = true
	}
	return out, nil
}

// child is one manifest of an index.
type child struct {
	Digest   string `json:"digest"`
	Platform *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
	Annotations map[string]string `json:"annotations"`
}

// childrenOf lists the manifests of the index b, none when b is no index.
func childrenOf(b []byte) []child {
	var m struct {
		Manifests []child `json:"manifests"`
	}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m.Manifests
}

// wanted are the manifests of an index that run on platforms, with the build
// attestations that name them. It gives nil when the index must stay whole: a
// manifest names no platform, none is wanted, or all are.
func wanted(all []child, platforms map[string]bool) map[string]bool {
	keep := map[string]bool{}
	for _, c := range all {
		if c.Platform == nil {
			return nil
		}
		if platforms[c.Platform.OS+"/"+c.Platform.Architecture] {
			keep[c.Digest] = true
		}
	}
	if len(keep) == 0 {
		return nil
	}
	for _, c := range all {
		if keep[c.Annotations["vnd.docker.reference.digest"]] {
			keep[c.Digest] = true
		}
	}
	for _, c := range all {
		if !keep[c.Digest] {
			return keep
		}
	}
	return nil
}

// cut is the index b with only the manifests keep names, b itself in the
// annotation. The same input gives the same bytes, so every region has one digest.
func cut(b []byte, keep map[string]bool) ([]byte, error) {
	var all map[string]json.RawMessage
	var ms []json.RawMessage
	notes := map[string]string{}
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(all["manifests"], &ms); err != nil {
		return nil, err
	}
	if n := all["annotations"]; n != nil {
		if err := json.Unmarshal(n, &notes); err != nil {
			return nil, err
		}
	}
	if notes == nil { // "annotations": null
		notes = map[string]string{}
	}
	kept := []json.RawMessage{}
	for i, c := range childrenOf(b) {
		if keep[c.Digest] {
			kept = append(kept, ms[i])
		}
	}
	notes[indexAnnotation] = base64.StdEncoding.EncodeToString(b)
	var err error
	if all["manifests"], err = json.Marshal(kept); err != nil {
		return nil, err
	}
	if all["annotations"], err = json.Marshal(notes); err != nil {
		return nil, err
	}
	return json.Marshal(all)
}

// cutOf proves that b is a cut of the index d. It returns the manifests of
// that index and those b keeps, or nil when b is anything else.
func cutOf(b []byte, d string) ([]child, map[string]bool) {
	var m struct {
		Annotations map[string]string `json:"annotations"`
	}
	if json.Unmarshal(b, &m) != nil || m.Annotations[indexAnnotation] == "" {
		return nil, nil
	}
	whole, err := base64.StdEncoding.DecodeString(m.Annotations[indexAnnotation])
	if err != nil || digestOf(whole) != d {
		return nil, nil
	}
	keep := map[string]bool{}
	for _, c := range childrenOf(b) {
		keep[c.Digest] = true
	}
	if again, err := cut(whole, keep); err != nil || len(keep) == 0 || !bytes.Equal(again, b) {
		return nil, nil
	}
	return childrenOf(whole), keep
}

// cuttable: the item may lie on a registry as a cut index.
func (it item) cuttable() bool { return it.Kind == release.KindImage && len(it.Tags) > 0 }

// held is the digest the Sovereign's registry holds it as: the release's own,
// or that of a cut index at its first tag that is enough here; "" for none.
func (o Options) held(ctx context.Context, it item) (string, error) {
	ok, err := o.To.has(ctx, "manifests", it.Path, it.Digest)
	if err != nil || ok || !it.cuttable() {
		if ok {
			return it.Digest, err
		}
		return "", err
	}
	b, _, d, err := o.To.manifest(ctx, it.Path, it.Tags[0])
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	all, keep := cutOf(b, it.Digest)
	if ok, err := o.enough(it, all, keep); err != nil || !ok {
		return "", err
	}
	return d, nil
}

// enough: a cut of it with the manifests keep, of all, serves this Sovereign:
// nothing it lacks is named by digest in the release and, with --platforms,
// it has every wanted platform and need not be whole. A run without --platforms
// (a later release, the check) takes the cut the cutover made, unless it lacks a
// platform of --node-platforms.
func (o Options) enough(it item, all []child, keep map[string]bool) (bool, error) {
	if len(keep) == 0 || (len(o.Platforms) > 0 && o.Whole[it.Digest]) {
		return false, nil
	}
	named, err := o.named()
	if err != nil {
		return false, err
	}
	if named[it.Digest] {
		return false, nil
	}
	want := wanted(all, o.Platforms)
	if len(o.Platforms) > 0 && want == nil { // every manifest is wanted, a cut lacks one
		return false, nil
	}
	if len(lacks(all, keep, o.Nodes)) > 0 {
		return false, nil
	}
	for _, c := range all {
		if !keep[c.Digest] && (named[c.Digest] || want[c.Digest]) {
			return false, nil
		}
	}
	return true, nil
}

// lacks are the platforms of those in needed that the manifests all of an index
// have and the ones that keep names have not.
func lacks(all []child, keep, needed map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, c := range all {
		if c.Platform != nil && !keep[c.Digest] && needed[c.Platform.OS+"/"+c.Platform.Architecture] {
			out[c.Platform.OS+"/"+c.Platform.Architecture] = true
		}
	}
	return out
}

// lacking is an image held for some platforms and not for others that nodes here have.
type lacking struct{ what, platforms string }

func (e *lacking) Error() string {
	return e.what + " is held without " + e.platforms + ", which nodes here have"
}

// miss is why held gives nothing for it: a cut that lacks a platform of the nodes, or nothing is there.
func (o Options) miss(ctx context.Context, it item) error {
	if it.cuttable() {
		if b, _, _, err := o.To.manifest(ctx, it.Path, it.Tags[0]); err == nil {
			all, keep := cutOf(b, it.Digest)
			short := lacks(all, keep, o.Nodes)
			maps.Copy(short, lacks(all, keep, o.Platforms))
			if len(short) > 0 {
				return &lacking{it.String(), platformList(short)}
			}
		}
	}
	return &absent{it.String()}
}

// form is what is copied for the index b of it: b, or its cut. b is of the
// digest the release names.
func (o Options) form(it item, b []byte) ([]byte, error) {
	if len(o.Platforms) == 0 || !it.public || !it.cuttable() {
		return b, nil
	}
	all := childrenOf(b)
	keep := wanted(all, o.Platforms)
	if ok, err := o.enough(it, all, keep); err != nil || !ok {
		return b, err
	}
	return cut(b, keep)
}

// bring copies it to --to and returns the digest it has there: its own when whole
// is set, else its own or that of a cut.
func (o Options) bring(ctx context.Context, it item, whole bool) (string, error) {
	b, mt, err := o.manifest(ctx, it.src, it.Digest)
	if errors.Is(err, errNotFound) && !it.public && it.cuttable() {
		// The source may be a Sovereign's registry that holds a cut: it is taken as it is, when it is enough.
		if c, cmt, _, cerr := it.src[0].reg.manifest(ctx, it.src[0].repo, it.Tags[0]); cerr == nil {
			all, keep := cutOf(c, it.Digest)
			ok, eerr := o.enough(it, all, keep)
			if eerr != nil {
				return "", eerr
			}
			if ok {
				return digestOf(c), o.write(ctx, it.src, it.Path, digestOf(c), cmt, c)
			}
		}
	}
	if err != nil {
		return "", err
	}
	if !whole {
		if b, err = o.form(it, b); err != nil {
			return "", err
		}
	}
	return digestOf(b), o.write(ctx, it.src, it.Path, digestOf(b), mt, b)
}

var hexRe = regexp.MustCompile(`[0-9a-f]{64}`)

// maxNamed bounds the unpacked text of one artifact that is searched for digests.
const maxNamed = 256 << 20

// namedDigests are the digests in the content of the charts, the provider packs
// and the kit of a release, read on --to after they were copied. A digest there
// may be the image reference of a container; which one is not judged: every one
// counts. The bill is not read, it names every artifact.
func (o Options) namedDigests(ctx context.Context, items []item) (map[string]bool, error) {
	out := map[string]bool{}
	for _, it := range items[:len(items)-1] {
		if it.Kind != release.KindChart && it.Kind != release.KindProviderPack && !it.signed {
			continue
		}
		for n := 1; ; n++ {
			err := o.namedBy(ctx, it, out)
			if err == nil {
				break
			}
			o.logf("closure-copy: the digests that %s names: attempt %d failed: %v", it, n, err)
			if !again(err) || !o.pause(ctx, n, nil) {
				return nil, fmt.Errorf("the digests that %s names: %w", it, err)
			}
		}
	}
	return out, nil
}

// namedBy adds the digests in the layers of it to out.
func (o Options) namedBy(ctx context.Context, it item, out map[string]bool) error {
	b, _, _, err := o.To.manifest(ctx, it.Path, it.Digest)
	if err != nil {
		return err
	}
	var m struct {
		Layers []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for _, l := range m.Layers {
		if err := o.namedIn(ctx, it.Path, l.Digest, out); err != nil {
			return err
		}
	}
	return nil
}

func (o Options) namedIn(ctx context.Context, repo, d string, out map[string]bool) error {
	p, err := o.To.fetchBlob(ctx, repo, d, o.TempDir)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(p) }()
	f, err := os.Open(p) // #nosec G304 -- the file fetchBlob wrote
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	left := int64(maxNamed)
	return search(f, &left, out)
}

// search adds every digest in r to out, inside gzip and tar and the archives
// they hold (a chart with its subcharts). left is what may still be read.
func search(r io.Reader, left *int64, out map[string]bool) error {
	br := bufio.NewReaderSize(r, 1024)
	head, err := br.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if bytes.HasPrefix(head, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		return search(zr, left, out)
	}
	if len(head) == 512 && string(head[257:262]) == "ustar" {
		tr := tar.NewReader(br)
		for {
			if _, err := tr.Next(); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			if err := search(tr, left, out); err != nil {
				return err
			}
		}
	}
	b, err := io.ReadAll(io.LimitReader(br, *left+1))
	if err != nil {
		return err
	}
	if *left -= int64(len(b)); *left < 0 {
		return fmt.Errorf("its content is larger than %d bytes", int64(maxNamed))
	}
	for _, h := range hexRe.FindAll(b, -1) {
		out["sha256:"+string(h)] = true
	}
	return nil
}

// platformsIn names the platforms of the index b; a build attestation has none.
func platformsIn(b []byte) string {
	all := map[string]bool{}
	for _, c := range childrenOf(b) {
		if c.Platform != nil && c.Platform.OS != "unknown" {
			all[c.Platform.OS+"/"+c.Platform.Architecture] = true
		}
	}
	return platformList(all)
}

// platformList is the platforms in one text.
func platformList(p map[string]bool) string {
	var out []string
	for k := range p {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
