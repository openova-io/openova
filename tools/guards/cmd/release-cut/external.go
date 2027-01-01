package main

// external.go: the charts that another repository builds (SVC-370).
//
// The register holds each of them with its repository, its version, the digest of its manifest and
// its images with theirs. The cut copies such a chart, as it is, to the name and the version an
// installation pulls, and signs the chart and its images by the digests of the register. It reads
// the register line by line, as the list of the products' images is read: this module takes no
// YAML reader, so the form of the file is fixed and a line outside it is refused. That the lines
// are the entries a YAML reader finds, and no text inside a Blueprint, is judged by the release
// builder (outsideForm in core/cmd/sovereign-ops/internal/releasebuild/external.go), a guard of
// every cut. A version is published once: one the registry holds with another digest is never
// written over.

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	externalRegister = "platform/_catalog/external.yaml"
	externalSchema   = "schema: openova.io/catalog-external/v1"
)

var (
	externalRepo    = regexp.MustCompile(`^ghcr\.io/openova-io(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+$`)
	externalVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	// externalKeys are the lines of an entry in their order; an entry may lack one, and a fault
	// of it is then said by its name.
	externalKeys = []*regexp.Regexp{
		regexp.MustCompile(`^  - repository:(?: (\S+))?$`),
		regexp.MustCompile(`^    version:(?: (\S+))?$`),
		regexp.MustCompile(`^    digest:(?: (\S+))?$`),
		regexp.MustCompile(`^    images:(?: (\[\]))?$`),
		regexp.MustCompile(`^      - repository:(?: (\S+))?$`),
		regexp.MustCompile(`^        digest:(?: (\S+))?$`),
		regexp.MustCompile(`^    blueprint:()$`),
		regexp.MustCompile(`^      ()`),
	}
)

// The places of externalKeys.
const (
	keyRepository = iota
	keyVersion
	keyDigest
	keyImages
	keyImage
	keyImageDigest
	keyBlueprint
	keyBelow // a line of the Blueprint, which the catalog's generator reads
	keyNone  // after images: [], which no image may follow
)

// artifactAt is an artifact of a registry by the digest of its manifest.
type artifactAt struct{ repository, digest string }

func (a artifactAt) String() string { return a.repository + "@" + a.digest }

// externalEntry is one chart of the register.
type externalEntry struct {
	artifactAt
	version string
	images  []artifactAt
}

func (e externalEntry) name() string { return path.Base(e.repository) }
func (e externalEntry) key() string  { return e.name() + " " + e.version }

// target is the repository the cut copies the chart to, where an installation pulls it.
func (e externalEntry) target() string {
	return productImageHost + productImageOwner + "/" + e.name()
}

// readExternals are the entries of the register's text, or everything that is wrong with it. An
// empty text is a commit without the register: it has no entry.
func readExternals(text string) (entries []externalEntry, err error) {
	if text == "" {
		return nil, nil
	}
	var wrong []string
	head, last := 0, keyBlueprint // what came: 1 the schema, 2 entries:, 3 entries: []
	for i, l := range strings.Split(text, "\n") {
		if blankOrComment(l) {
			continue
		}
		switch {
		case head == 0 && l == externalSchema:
			head = 1
			continue
		case head == 1 && l == "entries:":
			head = 2
			continue
		case head == 1 && l == "entries: []":
			head = 3
			continue
		}
		key, value := -1, ""
		if head == 2 {
			key, value = externalLine(l, last, len(entries) == 0)
		}
		if key < 0 {
			wrong = append(wrong, fmt.Sprintf("%s:%d is not a line of the register's form: %s", externalRegister, i+1, l))
			continue
		}
		if last = key; key == keyImages && value != "" {
			last = keyNone
		}
		if key == keyRepository {
			entries = append(entries, externalEntry{artifactAt: artifactAt{repository: value}})
		}
		e := &entries[len(entries)-1]
		switch key {
		case keyVersion:
			e.version = value
		case keyDigest:
			e.digest = value
		case keyImage:
			e.images = append(e.images, artifactAt{repository: value})
		case keyImageDigest:
			e.images[len(e.images)-1].digest = value
		}
	}
	if head < 2 || (head == 2 && len(entries) == 0) {
		wrong = append(wrong, fmt.Sprintf("%s: needs %s, then the list entries", externalRegister, externalSchema))
	}
	seen := map[string]bool{}
	for i, e := range entries {
		wrong = append(wrong, e.faults(i+1)...)
		if e.repository != "" && seen[e.name()] {
			wrong = append(wrong, fmt.Sprintf("%s: entry %d: the chart %s is declared twice", externalRegister, i+1, e.name()))
		}
		seen[e.name()] = true
	}
	if len(wrong) > 0 {
		return nil, refuse("%s", strings.Join(wrong, "\n"))
	}
	return entries, nil
}

// externalLine is the key of a line of an entry that may follow the key last, and its value; -1:
// the line has no place there. first: no entry has begun.
func externalLine(l string, last int, first bool) (key int, value string) {
	for key, form := range externalKeys {
		m := form.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		var may bool
		switch key {
		case keyRepository:
			may = true
		case keyImage:
			may = last == keyImages || last == keyImage || last == keyImageDigest
		case keyImageDigest:
			may = last == keyImage
		case keyBelow:
			may = last == keyBlueprint || last == keyBelow
		case keyBlueprint:
			may = last != keyBlueprint && last != keyBelow
		default:
			may = last < key
		}
		if may && (!first || key == keyRepository) {
			return key, m[1]
		}
	}
	return -1, ""
}

// faults are the rules R1 to R3 of the register's form that entry n breaks.
func (e externalEntry) faults(n int) (out []string) {
	at := fmt.Sprintf("%s: entry %d ", externalRegister, n)
	for _, a := range append([]artifactAt{e.artifactAt}, e.images...) {
		if !externalRepo.MatchString(a.repository) {
			out = append(out, fmt.Sprintf("%snames the repository %q, want %s%s/<path> without a tag or a digest", at, a.repository, productImageHost, productImageOwner))
		}
		if !imageDigest.MatchString(a.digest) {
			out = append(out, fmt.Sprintf("%shas no digest of the form sha256: and 64 hex digits for %s", at, a.repository))
		}
	}
	if !externalVersion.MatchString(e.version) {
		out = append(out, fmt.Sprintf("%shas the version %q, want three numbers", at, e.version))
	}
	return out
}

// externals are the entries of the register of the commit.
func (j *imageJudge) externals() ([]externalEntry, error) {
	there, err := j.g.line("ls-tree", "--name-only", j.commit, "--", externalRegister)
	if err != nil || there == "" {
		return nil, err
	}
	text, err := j.g.run("cat-file", "blob", j.commit+":"+externalRegister)
	if err != nil {
		return nil, err
	}
	if text == "" {
		text = "\n" // an empty register is refused, a commit without one is not
	}
	return readExternals(text)
}

// differs refuses a version the registry holds with another digest than the register's.
func (e externalEntry) differs(h held) error {
	switch {
	case !h.there || h.digest == e.digest:
		return nil
	case h.digest == "":
		return fmt.Errorf("helm show chart %s %s printed no digest, so it cannot be compared with the one of %s", e.name(), e.version, externalRegister)
	}
	return refuse("%s is in the registry with the digest %s, and %s holds %s; a version is published once: give the entry a new version", e.key(), h.digest, externalRegister, e.digest)
}

// copyTo copies the chart to its name and version in our registry, unless the registry holds it,
// and reads it back. --preserve-digests makes the copy fail where its manifest would change.
func (e externalEntry) copyTo(r ociRegistry) error {
	h, err := r.Holds(e.name(), e.version)
	if err != nil {
		return fmt.Errorf("whether the registry holds %s could not be measured: %w", e.key(), err)
	}
	if err := e.differs(h); err != nil || h.there {
		return err
	}
	if _, err := lookPath("skopeo"); err != nil {
		return refuse("the program skopeo is missing: %s would stay uncopied", e.key())
	}
	if _, err := r.run("", "skopeo", "copy", "--insecure-policy", "--preserve-digests", "--multi-arch", "all", "--retry-times", "5",
		"docker://"+e.String(), "docker://"+e.target()+":"+e.version); err != nil {
		return fmt.Errorf("%s is not copied: %w", e.key(), err)
	}
	if h, err = r.Holds(e.name(), e.version); err != nil {
		return fmt.Errorf("whether the registry holds %s after its copy could not be measured: %w", e.key(), err)
	}
	if h.digest != e.digest {
		return refuse("%s was copied and the registry holds the digest %s, want %s", e.key(), h.digest, e.digest)
	}
	say(r.log, "product-images: copied %s to %s:%s\n", e, e.target(), e.version)
	return nil
}

// externalImages are what the cut signs of the entries: each chart where it was copied to, then
// its images at their source.
func externalImages(entries []externalEntry) (out []string) {
	for _, e := range entries {
		for _, a := range append([]artifactAt{{e.target(), e.digest}}, e.images...) {
			if !slices.Contains(out, a.String()) {
				out = append(out, a.String())
			}
		}
	}
	return out
}

// readExternals takes the entries of the worktree's register into the state.
func (s pinState) readExternals(w gitRepo) error {
	text, err := readIfThere(filepath.Join(w.dir, externalRegister))
	if err != nil {
		return err
	}
	entries, err := readExternals(text)
	if err != nil {
		return err
	}
	for _, e := range entries {
		s.external[e.key()] = e
	}
	return nil
}

// joined is a and b as one error: a refusal unless one of them is a failure to read.
func joined(a, b error) error {
	var r refusal
	for _, err := range []error{a, b} {
		if err != nil && !errors.As(err, &r) {
			return err
		}
	}
	if a == nil || b == nil {
		return errors.Join(a, b)
	}
	return refuse("%v\n%v", a, b)
}
