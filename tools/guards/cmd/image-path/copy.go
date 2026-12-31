package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// copier holds what every copy of one origin-copy run shares.
type copier struct {
	ctx          context.Context
	src, dst     *client
	whole        *client // dst with the time of a whole copy, to read a layer
	ghcr, origin *url.URL
	dir          string // this run's own folder
	authfile     string
	copyLimit    time.Duration
	limit        time.Duration // the time the reads of one image have, a copy aside
	settle       time.Duration // how long a fetched layer may take to be answered
	settleEvery  time.Duration
}

// copied is what became of one ref: its report line and the exit code it asks for.
type copied struct {
	line  string
	code  int
	wrote bool
}

func registryURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.User != nil {
		return nil, fmt.Errorf("%q is not <scheme>://<host>", raw)
	}
	return u, nil
}

// writeAuthfile writes the two registry logins for skopeo to a file only this
// user reads: a credential on the command line is visible to every process.
func writeAuthfile(dir string, logins map[string][2]string) (string, error) {
	type entry struct {
		Auth string `json:"auth"`
	}
	auths := map[string]entry{}
	for host, l := range logins {
		if l[0] != "" && l[1] != "" {
			auths[host] = entry{Auth: base64.StdEncoding.EncodeToString([]byte(l[0] + ":" + l[1]))}
		}
	}
	b, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "auth.json")
	return file, os.WriteFile(file, b, 0o600)
}

func runOriginCopy(ctx context.Context, args []string, in io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("origin-copy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	origin := fs.String("origin", "", "the origin registry, scheme and host")
	ghcr := fs.String("ghcr", "https://ghcr.io", "the registry the first-party images are published to")
	timeout := fs.Duration("timeout", 25*time.Second, "timeout of one request")
	copyLimit := fs.Duration("copy-timeout", 20*time.Minute, "timeout of the copy of one image, skopeo's own retries included")
	parallel := fs.Int("parallel", 6, "images handled at the same time")
	settle := fs.Duration("settle", 5*time.Minute, "how long the pull-through project may take to keep a layer it was asked for")
	settleEvery := fs.Duration("settle-every", 5*time.Second, "how often that is read again")
	pause := fs.Duration("retry-pause", time.Second, "the pause before a failed request is sent again, doubled each time")
	limit := fs.Duration("image-limit", 15*time.Minute, "the time all reads of one image have, a copy and the wait for -settle aside")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *origin == "" || *parallel < 1 {
		sayln(stdout, "ORIGIN-COPY CANNOT READ: usage: image-path origin-copy -origin <scheme://host> [-ghcr <scheme://host>] < refs")
		return 2
	}
	if os.Getenv("ORIGIN_USER") == "" || os.Getenv("ORIGIN_TOKEN") == "" {
		sayln(stdout, "ORIGIN-COPY CANNOT READ: no origin credential (ORIGIN_USER and ORIGIN_TOKEN): nothing is copied")
		return 2
	}
	c := copier{ctx: ctx, copyLimit: *copyLimit, limit: *limit, settle: *settle, settleEvery: *settleEvery}
	var err error
	if c.origin, err = registryURL(*origin); err == nil {
		c.ghcr, err = registryURL(*ghcr)
	}
	if err != nil {
		say(stdout, "ORIGIN-COPY CANNOT READ: %v\n", err)
		return 2
	}
	refs, err := readRefs(in)
	if err != nil || len(refs) == 0 {
		sayln(stdout, "ORIGIN-COPY CANNOT READ: no first-party image to copy")
		return 2
	}
	dir, err := os.MkdirTemp("", "origin-copy-")
	if err != nil {
		say(stdout, "ORIGIN-COPY CANNOT READ: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	c.dir = dir
	c.authfile, err = writeAuthfile(dir, map[string][2]string{
		c.ghcr.Host:   {os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN")},
		c.origin.Host: {os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN")},
	})
	if err != nil {
		say(stdout, "ORIGIN-COPY CANNOT READ: %v\n", err)
		return 2
	}

	c.src = newClient(ctx, *timeout, os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN"), c.ghcr.String()).patient(*pause)
	c.dst = newClient(ctx, *timeout, os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN"), c.origin.String()).patient(*pause)
	c.whole = newClient(ctx, *copyLimit, os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN"), c.origin.String()).patient(*pause)
	results := make([]copied, len(refs))
	each(len(refs), *parallel, func(i int) { results[i] = c.one(refs[i]) })

	var wrote, failed, unread int
	for _, r := range results {
		if r.line != "" {
			sayln(stdout, r.line)
		}
		switch {
		case r.wrote:
			wrote++
		case r.code == 1:
			failed++
		case r.code == 2:
			unread++
		}
	}
	say(stdout, "ORIGIN-COPY %d first-party image(s): %d copied to %s, %d failed, %d not read\n", len(refs), wrote, *origin, failed, unread)
	switch {
	case failed > 0:
		return 1
	case unread > 0:
		return 2
	}
	return 0
}

// one copies ref when the origin has nothing under its tag, or has ghcr's own
// image without a part of it (the child of the index, the config, a layer). It
// judges nothing: what it leaves as it is (another digest under the tag, an
// image ghcr lacks) origin-has names.
func (c *copier) one(ref string) copied {
	p, ok := locate(ref)
	if !ok {
		return copied{line: fmt.Sprintf("CANNOT READ %s: not a first-party image (%s...)", ref, firstParty), code: 2}
	}
	src, stop := c.src.within(c.limit)
	defer stop()
	have, err := pull(src, c.ghcr.String(), p.ghcr, p.reference)
	switch {
	case err != nil:
		return copied{line: fmt.Sprintf("CANNOT READ %s: ghcr: %v", ref, err), code: 2}
	case have.status == http.StatusNotFound || have.noAmd64:
		return copied{line: fmt.Sprintf("LEFT %s: ghcr does not serve it whole", ref)}
	case have.status != http.StatusOK:
		return copied{line: fmt.Sprintf("CANNOT READ %s: ghcr answered http=%d", ref, have.status), code: 2}
	}
	digest := have.image
	if have.index != "" {
		digest = have.index
	}
	dst, done := c.dst.within(c.limit)
	defer done()
	dst = dst.reader(c.origin.String(), p)
	got, err := pull(dst, c.origin.String(), p.origin, p.reference)
	switch {
	case err != nil:
		return copied{line: fmt.Sprintf("CANNOT READ %s: the origin %s: %v", ref, c.origin, err), code: 2}
	case got.status == http.StatusNotFound && p.through:
		return copied{line: fmt.Sprintf("LEFT %s: the origin's pull-through project does not serve it, and nobody can push into that project", ref)}
	case got.status == http.StatusNotFound && (!got.inChild || got.index == have.index):
		// Absent, or ghcr's own index without its image: copy.
	case got.status == http.StatusNotFound || got.status == http.StatusOK:
		if got.status != http.StatusOK || got.image != have.image || got.index != have.index {
			return copied{line: fmt.Sprintf("LEFT %s: the origin's tag carries another digest than ghcr's %s, and a tag is never overwritten here", ref, digest)}
		}
		gone, err := dst.lacks(c.origin.String(), p.origin, got.image)
		if err != nil {
			return copied{line: fmt.Sprintf("CANNOT READ %s: the origin %s: %v", ref, c.origin, err), code: 2}
		}
		if gone.none() {
			return copied{}
		}
		if p.through {
			return c.fill(ref, p, dst.pass == "", gone, digest)
		}
		// ghcr's own image, without a blob of it: copy it again. skopeo also
		// brings a child of the index that this read did not look at.
	default:
		return copied{line: fmt.Sprintf("CANNOT READ %s: the origin %s answered http=%d", ref, c.origin, got.status), code: 2}
	}
	words, err := c.skopeo(p.ghcr, p.reference, digest)
	if err != nil {
		return copied{line: fmt.Sprintf("COPY FAILED %s: %v: %s", ref, err, words), code: 1}
	}
	sent, err := c.resend(p)
	switch {
	case err != nil:
		return copied{line: fmt.Sprintf("COPY FAILED %s: %v", ref, err), code: 1}
	case sent > 0:
		return copied{line: fmt.Sprintf("COPIED %s %s (%d blob(s) sent again)", ref, digest, sent), wrote: true}
	}
	return copied{line: fmt.Sprintf("COPIED %s %s", ref, digest), wrote: true}
}

// resend reads the image skopeo has just copied and sends each blob the origin
// still does not serve: skopeo skips a blob the origin says it has, also one the
// origin only remembers. It says how many it sent. An image the origin does not
// serve at all is left for origin-has to name.
func (c *copier) resend(p place) (int, error) {
	base := c.origin.String()
	dst, done := c.dst.within(c.limit)
	defer done()
	got, err := pull(dst, base, p.origin, p.reference)
	if err != nil {
		return 0, fmt.Errorf("the copy could not be read again: %w", err)
	}
	if got.status != http.StatusOK || got.noAmd64 {
		return 0, nil
	}
	gone, err := dst.lacks(base, p.origin, got.image)
	if err != nil {
		return 0, fmt.Errorf("the copy could not be read again: %w", err)
	}
	if gone.none() {
		return 0, nil
	}
	blobs := gone.layers
	if gone.config != "" {
		blobs = append([]string{gone.config}, blobs...)
	}
	for _, b := range blobs {
		if err := c.sendBlob(p, b); err != nil {
			return 0, fmt.Errorf("the origin does not serve %s, and blob %s could not be sent again: %w", gone, short(b), err)
		}
	}
	again, stop := c.dst.within(c.limit)
	defer stop()
	left, err := again.lacks(base, p.origin, got.image)
	if err != nil {
		return 0, fmt.Errorf("the copy could not be read again: %w", err)
	}
	if !left.none() {
		return 0, fmt.Errorf("the origin took %d blob(s) again and still does not serve %s", len(blobs), left)
	}
	return len(blobs), nil
}

// sendBlob reads one blob whole from ghcr and uploads it to the origin.
func (c *copier) sendBlob(p place, digest string) error {
	file := filepath.Join(c.dir, strings.NewReplacer("/", "_", ":", "_").Replace(p.origin+"@"+p.reference+"@"+digest))
	defer func() { _ = os.Remove(file) }()
	src, stop := c.src.taking(c.copyLimit / 3).within(c.copyLimit)
	defer stop()
	src.keep = file
	r := src.doLimit(http.MethodGet, fmt.Sprintf("%s/v2/%s/blobs/%s", c.ghcr, p.ghcr, digest), http.Header{}, unkept)
	switch {
	case r.err != nil:
		return fmt.Errorf("ghcr: %w", r.err)
	case r.status != http.StatusOK:
		return fmt.Errorf("ghcr answered http=%d", r.status)
	case r.sum != digest:
		return fmt.Errorf("ghcr served other bytes (%s)", short(r.sum))
	}
	whole, done := c.whole.within(c.copyLimit)
	defer done()
	return whole.upload(c.origin.String(), p.origin, digest, file)
}

// fill has the origin's pull-through project fetch and keep the layers it
// lacks: each is read whole through it, then asked for by HEAD until it is
// there. A config the project does not serve is beyond it: reading it was
// already asking for it. anonymous: the project refuses the login.
func (c *copier) fill(ref string, p place, anonymous bool, gone lost, digest string) copied {
	failed := func(format string, a ...any) copied {
		return copied{line: fmt.Sprintf("COPY FAILED %s: the origin's pull-through project ", ref) + fmt.Sprintf(format, a...), code: 1}
	}
	if gone.config != "" {
		return failed("does not serve %s: its cached copy has to be deleted there", gone)
	}
	whole, stop := c.whole.within(c.copyLimit)
	defer stop()
	if anonymous {
		whole = whole.anonymous()
	}
	for _, b := range gone.layers {
		r := whole.doLimit(http.MethodGet, fmt.Sprintf("%s/v2/%s/blobs/%s", c.origin, p.origin, b), http.Header{}, unkept)
		switch {
		case r.err != nil:
			return failed("broke off layer %s: %v", short(b), r.err)
		case r.status != http.StatusOK:
			return failed("answered layer %s with http=%d", short(b), r.status)
		case r.sum != b:
			return failed("served layer %s with other bytes (%s)", short(b), short(r.sum))
		}
	}
	dst, done := c.dst.within(c.settle + c.limit)
	defer done()
	if anonymous {
		dst = dst.anonymous()
	}
	left, _, err := dst.reread(c.origin.String(), p.origin, gone.layers, time.Now(), c.settle, c.settleEvery, true)
	switch {
	case err != nil:
		return failed("could not be read again: %v", err)
	case len(left) > 0:
		return failed("served %d layer(s) and did not keep them within %s, first %s", len(left), c.settle, short(left[0]))
	}
	return copied{line: fmt.Sprintf("COPIED %s %s (%d layer(s) fetched through the pull-through project)", ref, digest, len(gone.layers)), wrote: true}
}

// skopeo copies path from ghcr to the origin with the flags of the warm-up
// (.github/workflows/warmup-bastion-harbor.yaml). The source is the digest that
// was read, never the tag, so the tag cannot receive an image pushed since. A
// transient failure is retried by skopeo itself, with its backoff; a refusal is
// not. It returns skopeo's own last words with an error.
func (c *copier) skopeo(path, reference, digest string) (string, error) {
	sep := ":"
	if strings.HasPrefix(reference, "sha256:") {
		sep = "@"
	}
	args := []string{"--command-timeout", c.copyLimit.String(), "copy", "--insecure-policy", "--preserve-digests", "--multi-arch", "all",
		"--retry-times", "5", "--authfile", c.authfile,
		fmt.Sprintf("--src-tls-verify=%t", c.ghcr.Scheme == "https"),
		fmt.Sprintf("--dest-tls-verify=%t", c.origin.Scheme == "https"),
		fmt.Sprintf("docker://%s/%s@%s", c.ghcr.Host, path, digest),
		fmt.Sprintf("docker://%s/%s%s%s", c.origin.Host, path, sep, reference)}
	out, err := exec.CommandContext(c.ctx, "skopeo", args...).CombinedOutput() //nolint:gosec // G204: no shell; the refs are read from this repository's own charts
	if err != nil {
		return lastWords(string(out)), err
	}
	return "", nil
}

// lastWords is the last three lines of a program's output on one line.
func lastWords(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " | ")
}
