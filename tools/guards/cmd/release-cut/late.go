package main

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ghcr.io can answer a read right after a write as if the write had not happened. Seen on the first
// push of a new package: helm stored the manifest by its digest, read it back and got "not found",
// and in another cut cosign was refused the pull token of a package pushed a moment before. This
// file names those two answers and asks again for them, and for nothing else: any other failure
// ends the cut at once, and an answer that lasts ends it after the last wait.

// lateWaits are the waits before each new try, and lateSleep is how they are waited (a test sets it).
var (
	lateWaits = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute}
	lateSleep = time.Sleep
)

// lateTag is what `helm push` prints when every blob and the manifest are stored by digest and the
// read of that manifest, which comes before the write of the tag, is answered 404.
var lateTag = regexp.MustCompile(`failed to perform "Tag" on destination: (sha256:[0-9a-f]{64}): not found`)

// waitLate says why the cut waits, and waits.
func (r ociRegistry) waitLate(what string, wait time.Duration) {
	if r.log != nil {
		say(r.log, "batch: the registry does not show %s yet; asked again in %s\n", what, wait)
	}
	lateSleep(wait)
}

// push pushes the package and returns its digest; held is true when the version turned out to be
// in the registry with this content, so that nothing was left to push.
//
// A push refused with lateTag is tried again. It cannot publish a second chart: it is the same
// file, of which helm makes the same manifest (the creation time in it is the file's), the version
// is read again before each try and one with other content refuses the cut, and a try that ends at
// another digest than the refused one is an error. A version that cannot be read is not pushed.
func (r ociRegistry) push(dir, tgz, name, version, hash string) (digest string, held bool, err error) {
	digest, refused, err := r.pushOnce(dir, tgz)
	first := refused
	for _, wait := range lateWaits {
		if refused == "" {
			break
		}
		r.waitLate(name+" "+version+" ("+first+")", wait)
		h, herr := r.Holds(name, version)
		switch {
		case herr != nil:
			err = fmt.Errorf("whether the registry holds %s %s could not be read before its next push: %w", name, version, herr)
			continue
		case h.there && h.hash != hash:
			return "", false, heldTwice(name, version, h.hash, hash)
		case h.there:
			return "", true, nil
		}
		digest, refused, err = r.pushOnce(dir, tgz)
		if got := digest + refused; got != "" && got != first {
			return "", false, fmt.Errorf("two pushes of %s gave two digests, %s and %s", tgz, first, got)
		}
	}
	return digest, false, err
}

// pushOnce is one `helm push`. refused is the digest of a push that failed with lateTag.
func (r ociRegistry) pushOnce(dir, tgz string) (digest, refused string, err error) {
	out, err := r.run(dir, "helm", "push", tgz, r.repo)
	if err != nil {
		if m := lateTag.FindStringSubmatch(out); m != nil {
			refused = m[1]
		}
		return "", refused, err
	}
	m := digestLine.FindStringSubmatch(out)
	if m == nil {
		return "", "", fmt.Errorf("helm push %s printed no digest: %s", tgz, strings.TrimSpace(out))
	}
	return m[1], "", nil
}

// cosign runs cosign on image (<host>/<org>/<name>@<digest>), its last argument, and again while
// the registry does not show that image yet. The digest is fixed, so a new try signs or attests the
// same package; a second signature of it is harmless.
func (r ociRegistry) cosign(image string, args ...string) error {
	args = append(args, image)
	out, err := r.run("", "cosign", args...)
	for _, wait := range lateWaits {
		if err == nil || !lateRead(out, image) {
			break
		}
		r.waitLate(image, wait)
		out, err = r.run("", "cosign", args...)
	}
	return err
}

// lateRead is whether the output says that the registry refused the pull token of the image's
// package, or does not know the image's manifest.
func lateRead(out, image string) bool {
	path, digest, _ := strings.Cut(image, "@")
	host, pkg, _ := strings.Cut(path, "/")
	return strings.Contains(out, "https://"+host+"/token?scope="+url.QueryEscape("repository:"+pkg+":pull")+"&service="+host+": UNAUTHORIZED") ||
		strings.Contains(out, "https://"+host+"/v2/"+pkg+"/manifests/"+digest+": MANIFEST_UNKNOWN")
}
