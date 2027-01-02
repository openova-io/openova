package main

// productimages.go: the images of the products' charts that another build made.
//
// A workflow of this repository signs the image it builds. An image of ours that the default values
// of a chart under products/ name and no workflow here builds has no signature until the cut signs
// it, by the digest that the one list, productImageList, holds for it. One that is named by a tag
// alone, is not in the list, or is listed with another digest refuses the cut, named with its chart;
// so does a line that names an image of ours in a form this file cannot read. An entry whose tag and
// digest are empty, in a chart that takes no appVersion for an empty tag, names no image yet: it is
// printed and not signed. Everything is read from one commit, and nothing is signed before all of
// it is judged. The charts that another repository builds and their images are judged and signed
// here too, by the digests of their register (external.go).

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	productImageList  = "tools/guards/cmd/release-cut/product-images.txt"
	productImageHost  = "ghcr.io/"
	productImageOwner = "openova-io"
)

var (
	// ownedName is a place of a line that holds our name in the registry: a scheme, the host, the
	// rest of the repository, a tag, a digest.
	ownedName   = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)?((?:[\w.\\-]+(?::\d+)?/)*)openova-io\b(?:/([\w./-]*\w))?(?::([\w.-]+))?(?:@([\w:+.-]*))?`)
	imageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// ownerImage is an image a template names behind the owner that the chart's values hold.
	ownerImage = regexp.MustCompile(`organization\s*\}\}/([a-z0-9][a-z0-9._-]*)`)
	// versionLabel is a label or a field that states the version, not the tag of an image.
	versionLabel = regexp.MustCompile(`^\s*["']?[\w./-]*version["']?:`)
)

// productImage is one place of a product's chart that names an image of ours.
type productImage struct {
	chart, at   string // products/<name>/chart, and the file and line
	repository  string
	tag, digest string
}

func runProductImages(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("product-images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout")
	commit := fs.String("commit", "HEAD", "the commit to judge: the cut's, or one of main")
	sign := fs.Bool("sign", false, "sign the images once all of them are judged")
	signKey := fs.String("sign-key", "", "the cosign key (env://RELEASE_KEY); keyless signing needs no key")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		say(stderr, "usage: release-cut product-images [-repo <dir>] [-commit <commit>] [-sign [-sign-key <key>]]\n")
		return 2
	}
	images, entries, err := judgeProductImages(gitRepo{dir: filepath.Clean(*repo)}, *commit, stdout)
	if err == nil && *sign {
		err = signProductImages(images, entries, *signKey, stderr)
	}
	return exitCode(stderr, "product-images", err)
}

// judgeProductImages are the images of the commit to sign, `<repository>@<digest>`, each once, and
// the entries of its register of charts. The faults of both are in the error.
func judgeProductImages(g gitRepo, commit string, w io.Writer) ([]string, []externalEntry, error) {
	top, err := g.line("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, nil, err
	}
	g.dir = top // a path of Git is read from the root
	sha, err := g.line("rev-parse", "--verify", "--quiet", commit+"^{commit}")
	if err != nil {
		return nil, nil, fmt.Errorf("%s is no commit of this checkout: %w", commit, err)
	}
	j := &imageJudge{g: g, commit: sha}
	images, err := j.judgeListed(w)
	entries, wrong := j.externals()
	if err = joined(err, wrong); err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		say(w, "registered chart: %s as %s\n", e, e.key())
		for _, a := range e.images {
			say(w, "registered image: %s\n", a)
		}
	}
	return images, entries, nil
}

// judgeListed are the images the products' charts name, each held by the list.
func (j *imageJudge) judgeListed(w io.Writer) ([]string, error) {
	listed, wrong, err := j.productImageList()
	if err != nil {
		return nil, err
	}
	named, unread, err := j.chartImages()
	if err != nil {
		return nil, err
	}
	wrong = append(wrong, unread...)
	var out []string
	used := map[string]bool{}
	for _, p := range named {
		used[p.repository] = true
		image := p.repository + "@" + p.digest
		switch want, ok := listed[p.repository]; {
		case p.tag+p.digest == "":
			say(w, "not published yet: %s %s\n", p.chart, p.repository)
		case p.digest == "":
			wrong = append(wrong, fmt.Sprintf("%s (%s) is named by the tag %s and has no digest", p.repository, p.at, p.tag))
		case !imageDigest.MatchString(p.digest):
			wrong = append(wrong, fmt.Sprintf("%s (%s) has the digest %q, want sha256: and 64 hex digits", p.repository, p.at, p.digest))
		case !ok:
			wrong = append(wrong, fmt.Sprintf("%s (%s) is not in the list %s", image, p.at, productImageList))
		case want != p.digest:
			wrong = append(wrong, fmt.Sprintf("%s (%s) is listed with another digest, %s", image, p.at, want))
		case !slices.Contains(out, image):
			out = append(out, image)
		}
	}
	for _, repository := range sortedKeys(listed) {
		if !used[repository] {
			say(w, "listed and not signed: %s: no product's chart names it, or a workflow here builds and signs it\n", repository)
		}
	}
	if len(wrong) > 0 {
		return nil, refuse("%d product image(s) of %s cannot be signed by a listed digest: %s", len(wrong), short(j.commit), strings.Join(wrong, "; "))
	}
	for _, image := range out {
		say(w, "listed by digest: %s\n", image)
	}
	say(w, "product images of %s: %d to sign\n", short(j.commit), len(out))
	return out, nil
}

// signProductImages copies the chart of each entry that the registry lacks, then signs the charts,
// their images and the products' images by digest, as the cut signs a chart.
func signProductImages(images []string, entries []externalEntry, signKey string, stderr io.Writer) error {
	registered := externalImages(entries)
	images = append(registered, slices.DeleteFunc(images, func(image string) bool { return slices.Contains(registered, image) })...)
	if len(images) == 0 {
		return nil
	}
	r := ociRegistry{repo: "oci://" + productImageHost + productImageOwner, org: productImageOwner, signKey: signKey, keyless: os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") != "", run: logRunner(tools(), stderr), log: stderr}
	if r.signKey == "" && !r.keyless {
		return refuse("no -sign-key and no keyless signing: %s would stay unsigned", strings.Join(images, ", "))
	}
	if _, err := lookPath("cosign"); err != nil {
		return refuse("the program cosign is missing: %s would stay unsigned", strings.Join(images, ", "))
	}
	for _, e := range entries {
		if err := e.copyTo(r); err != nil {
			return err
		}
	}
	for _, image := range images {
		if err := r.signature(image); err != nil {
			return fmt.Errorf("%s is not signed: %w", image, err)
		}
		say(stderr, "product-images: signed %s\n", image)
	}
	return nil
}

// productImageList reads the list of the commit: repository -> digest, and what is wrong with it. A
// commit without the file lists nothing.
func (j *imageJudge) productImageList() (listed map[string]string, wrong []string, err error) {
	listed = map[string]string{}
	there, err := j.g.line("ls-tree", "--name-only", j.commit, "--", productImageList)
	if err != nil || there == "" {
		return listed, nil, err
	}
	text, err := j.g.run("cat-file", "blob", j.commit+":"+productImageList)
	if err != nil {
		return nil, nil, err
	}
	for i, l := range strings.Split(text, "\n") {
		if blankOrComment(l) {
			continue
		}
		at, f := fmt.Sprintf("%s:%d", productImageList, i+1), strings.Fields(l)
		switch {
		case len(f) != 2 || !strings.HasPrefix(f[0], productImageHost+productImageOwner+"/") || strings.ContainsAny(strings.TrimPrefix(f[0], productImageHost), ":@"):
			wrong = append(wrong, fmt.Sprintf("%s is %q, want `%s%s/<name> <digest>`", at, strings.TrimSpace(l), productImageHost, productImageOwner))
		case !imageDigest.MatchString(f[1]):
			wrong = append(wrong, fmt.Sprintf("%s (%s) has the digest %q, want sha256: and 64 hex digits", f[0], at, f[1]))
		case listed[f[0]] != "" && listed[f[0]] != f[1]:
			wrong = append(wrong, fmt.Sprintf("%s (%s) is listed twice, with %s and %s", f[0], at, listed[f[0]], f[1]))
		default:
			listed[f[0]] = f[1]
		}
	}
	return listed, wrong, nil
}

// chartImages are the images of ours that the default values of the charts under products/ name
// and no workflow of the commit builds; unread are the lines that name one in no known form.
func (j *imageJudge) chartImages() (named []productImage, unread []string, err error) {
	builds, err := j.imageBuilds()
	if err != nil {
		return nil, nil, err
	}
	built := map[string]bool{}
	for _, b := range builds {
		for _, image := range b.images {
			built[productImageHost+image] = true
		}
	}
	if j.files, err = j.readFiles(productImageOwner+`|\.Chart\.AppVersion|organization`, "products"); err != nil {
		return nil, nil, err
	}
	for _, f := range sortedKeys(j.files) {
		chart, ok := strings.CutSuffix(f, "/values.yaml")
		if !ok || strings.Contains(f, "/tests/") || strings.Contains(f, "/testdata/") || strings.Contains(f, "/ci/") {
			continue
		}
		for i, l := range j.files[f] {
			if blankOrComment(l) {
				continue
			}
			found, ok := j.imagesOfLine(chart, j.files[f], i)
			at := fmt.Sprintf("%s:%d", f, i+1)
			if !ok {
				unread = append(unread, fmt.Sprintf("%s names an image of ours in a form that cannot be read: %s", at, strings.TrimSpace(l)))
			}
			for _, p := range found {
				if built[p.repository] {
					continue
				}
				p.chart, p.at = chart, at
				if p.tag+p.digest == "" && j.tagFallsBack(chart) {
					p.tag = "of the chart's appVersion"
				}
				named = append(named, p)
			}
		}
	}
	return named, unread, nil
}

// imagesOfLine are the images of ours that line i of a chart's values names; false: one cannot be
// read. An address with another scheme than docker:// and a page of github.com are no image.
func (j *imageJudge) imagesOfLine(chart string, lines []string, i int) (out []productImage, ok bool) {
	l := body(lines[i])
	ok = true
	for _, m := range ownedName.FindAllStringSubmatchIndex(l, -1) {
		part := func(n int) string {
			if m[2*n] < 0 {
				return ""
			}
			return l[m[2*n]:m[2*n+1]]
		}
		host := part(2)
		if (part(1) != "" && part(1) != "docker://") || strings.HasPrefix(host, "github.com/") {
			continue
		}
		pairs, key, whole := pairsAround(lines, i, l, m[0], m[1])
		if !whole || (host != "" && host != productImageHost) || (part(3) == "" && key != "organization") {
			ok = false
			continue
		}
		owner := productImageHost + productImageOwner
		if key == "organization" {
			// The owner alone: the chart's templates name the images behind it.
			for _, name := range j.behindOwner(chart) {
				out = append(out, productImage{repository: strings.TrimSuffix(owner+"/"+part(3), "/") + "/" + name, tag: "of the chart's values"})
			}
			continue
		}
		p := productImage{repository: owner + "/" + part(3), tag: part(4), digest: part(5)}
		if key == "repository" && p.tag+p.digest == "" {
			tag, hasTag := pairs["tag"]
			digest, hasDigest := pairs["digest"]
			p.tag, p.digest = tag, digest
			if before, after, both := strings.Cut(tag, "@"); both && digest == "" {
				p.tag, p.digest = before, after
			}
			ok = ok && (hasTag || hasDigest)
		} else if p.tag+p.digest == "" {
			p.tag = "latest" // what a reference without a tag means
		}
		out = append(out, p)
	}
	return out, ok
}

// pairsAround are the keys and values of the mapping that holds l[from:to] of line i, and the key
// that holds it: a mapping in braces on the line, else the block of the line. false: the braces do
// not close on the line.
func pairsAround(lines []string, i int, l string, from, to int) (pairs map[string]string, key string, ok bool) {
	pairs = map[string]string{}
	put := func(k, v string) {
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if v == "null" || v == "~" {
			v = ""
		}
		pairs[strings.Trim(strings.TrimSpace(k), `"'`)] = v
	}
	open := strings.LastIndex(l[:from], "{")
	if open < 0 || strings.Contains(l[open:from], "}") {
		for k, v := range keysBeside(lines, i) {
			put(k, v.value)
		}
		key, _ = plainPair(lines[i])
		return pairs, strings.Trim(key, `"'`), true
	}
	end := strings.IndexAny(l[to:], "{}")
	if end < 0 || l[to+end] == '{' {
		return pairs, "", false
	}
	at := open + 1
	for _, pair := range strings.Split(l[at:to+end], ",") {
		k, v, _ := strings.Cut(pair, ":")
		put(k, v)
		if at <= from && from < at+len(pair) {
			key = strings.Trim(strings.TrimSpace(k), `"'`)
		}
		at += len(pair) + 1
	}
	return pairs, key, true
}

// templateLines are the lines of the chart's templates.
func (j *imageJudge) templateLines(chart string) (out []string) {
	for _, f := range sortedKeys(j.files) {
		if strings.HasPrefix(f, chart+"/templates/") {
			out = append(out, j.files[f]...)
		}
	}
	return out
}

// behindOwner are the names the chart's templates write behind the owner that its values hold.
func (j *imageJudge) behindOwner(chart string) (out []string) {
	for _, m := range ownerImage.FindAllStringSubmatch(strings.Join(j.templateLines(chart), "\n"), -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// tagFallsBack: a template of the chart uses the chart's appVersion for more than a version label,
// so an empty tag names the image of that version.
func (j *imageJudge) tagFallsBack(chart string) bool {
	return slices.ContainsFunc(j.templateLines(chart), func(l string) bool {
		return strings.Contains(l, ".Chart.AppVersion") && !versionLabel.MatchString(l)
	})
}
