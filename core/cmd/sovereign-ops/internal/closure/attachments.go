package closure

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// An image for more than one platform is an index, and a node runs the manifest
// the index names for its platform. A signature or a bill of materials beside the
// index names the index alone, so a build writes both beside each platform's
// manifest too. The copy carries both kinds: what lies beside the digest of the
// release, and what lies beside each platform's manifest that --to holds, also
// where the index is held as a cut of it, for the manifests of a cut keep their
// digests.
//
// An image whose platforms the release key signed is refused when one of them is
// without a signature of that key or without its bill (platformsSigned). An image
// of someone else carries what its registry has, and nothing of it is judged. An
// image the release key signed as a whole only, as builds did before they signed
// each platform, is copied as before and counted in the evidence.

// platformImages are the manifests of the index b that a node runs: not the build
// attestations. They are none for an image of one platform and for no index, whose
// signature and bill lie beside the digest of the release itself.
func platformImages(b []byte, whole string) []child {
	all, _ := cutOf(b, whole)
	if all == nil {
		all = childrenOf(b)
	}
	if len(images(all)) < 2 {
		return nil
	}
	return images(childrenOf(b))
}

func images(all []child) []child {
	var out []child
	for _, c := range all {
		if c.Annotations["vnd.docker.reference.digest"] == "" && (c.Platform == nil || c.Platform.OS != "unknown") {
			out = append(out, c)
		}
	}
	return out
}

// name is the platform of c, its digest when the index names none.
func (c child) name() string {
	if c.Platform == nil || c.Platform.OS == "" {
		return c.Digest
	}
	return c.Platform.OS + "/" + c.Platform.Architecture
}

// carry copies what the source holds beside the digest d of it, and returns how
// many attachments that is.
func (o Options) carry(ctx context.Context, it item, d string) (int, error) {
	n := 0
	for _, s := range attachmentSuffixes {
		t := attachmentTag(d, s)
		at, err := o.attachment(ctx, it.src, t)
		if err != nil {
			return n, err
		}
		if at == "" {
			continue
		}
		if err := o.copyManifest(ctx, it.src, it.Path, at); err != nil {
			return n, fmt.Errorf("the attachment %s: %w", t, err)
		}
		// An attachment follows the origin: cosign rewrites the tag when it adds a signature.
		if err := o.tag(ctx, it.Path, t, at, at, true); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// carryAll is carry for the digest of the release, unless --to holds a cut of it,
// and for each platform of the image that --to holds as the digest as. It refuses an
// image of which one platform then lacks what the others have.
func (o Options) carryAll(ctx context.Context, it item, as string) (int, error) {
	n := 0
	if as == it.Digest {
		var err error
		if n, err = o.carry(ctx, it, it.Digest); err != nil {
			return n, err
		}
	}
	if it.Kind != release.KindImage {
		return n, nil
	}
	b, _, _, err := o.To.manifest(ctx, it.Path, as)
	if err != nil {
		return n, err
	}
	each := platformImages(b, it.Digest)
	for _, c := range each {
		more, err := o.carry(ctx, it, c.Digest)
		if n += more; err != nil {
			return n, fmt.Errorf("%s: %w", c.name(), err)
		}
	}
	_, err = o.platformsSigned(ctx, it, each)
	return n, err
}

// platformsSigned says whether the release key signed the platforms each of it on
// --to. Once it signed one of them, each must carry a signature that verifies with
// the key and names it, and its bill of materials; else the image is refused.
func (o Options) platformsSigned(ctx context.Context, it item, each []child) (bool, error) {
	var signed []string
	var lacks []error
	for _, c := range each {
		err := verifySigned(ctx, o.To, it.Path, c.Digest, o.Key)
		if isUnproven(err) {
			lacks = append(lacks, fmt.Errorf("%s: %w", c.name(), err))
			continue
		}
		if err != nil {
			return false, err
		}
		signed = append(signed, c.name())
		t := attachmentTag(c.Digest, ".att")
		if d, err := o.To.headTag(ctx, it.Path, t); err != nil {
			return false, err
		} else if d == "" {
			lacks = append(lacks, fmt.Errorf("%s: %s/%s@%s has no bill of materials (no tag %s)", c.name(), o.To, it.Path, c.Digest, t))
		}
	}
	if len(signed) > 0 && len(lacks) > 0 {
		return false, fmt.Errorf("the release key signed %s of this image, and a platform lacks its signature or its bill of materials: refused: %w",
			strings.Join(signed, ", "), errors.Join(lacks...))
	}
	return len(signed) > 0, nil
}

// provable counts the images of several platforms the release key signed: each
// platform for itself, or the image as a whole only.
type provable struct{ each, whole int }

// judge counts it, whose index --to holds as b, and refuses it as platformsSigned does.
func (p *provable) judge(ctx context.Context, o Options, it item, b []byte) error {
	each := platformImages(b, it.Digest)
	if len(each) == 0 {
		return nil
	}
	ok, err := o.platformsSigned(ctx, it, each)
	if err != nil {
		return err
	}
	if ok {
		p.each++
		return nil
	}
	err = verifySigned(ctx, o.To, it.Path, it.Digest, o.Key)
	if isUnproven(err) {
		return nil
	}
	if err == nil {
		p.whole++
	}
	return err
}

func (p provable) String() string {
	s := ""
	if p.each > 0 {
		s = fmt.Sprintf("; %d images carry the signature and the bill of materials of each platform", p.each)
	}
	if p.whole > 0 {
		s += fmt.Sprintf("; %d images for several platforms are signed as a whole only, not for each platform", p.whole)
	}
	return s
}
