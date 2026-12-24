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
	"sync"
	"time"
)

// copier holds what every copy of one origin-copy run shares.
type copier struct {
	src, dst     *client
	ghcr, origin *url.URL
	authfile     string
	copyLimit    time.Duration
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

func runOriginCopy(args []string, in io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("origin-copy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	origin := fs.String("origin", "", "the origin registry, scheme and host")
	ghcr := fs.String("ghcr", "https://ghcr.io", "the registry the first-party images are published to")
	timeout := fs.Duration("timeout", 25*time.Second, "timeout of one request")
	copyLimit := fs.Duration("copy-timeout", 20*time.Minute, "timeout of the copy of one image, skopeo's own retries included")
	parallel := fs.Int("parallel", 6, "images handled at the same time")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *origin == "" || *parallel < 1 {
		sayln(stdout, "ORIGIN-COPY CANNOT READ: usage: image-path origin-copy -origin <scheme://host> [-ghcr <scheme://host>] < refs")
		return 2
	}
	if os.Getenv("ORIGIN_USER") == "" || os.Getenv("ORIGIN_TOKEN") == "" {
		sayln(stdout, "ORIGIN-COPY CANNOT READ: no origin credential (ORIGIN_USER and ORIGIN_TOKEN): nothing is copied")
		return 2
	}
	c := copier{copyLimit: *copyLimit}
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
	c.authfile, err = writeAuthfile(dir, map[string][2]string{
		c.ghcr.Host:   {os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN")},
		c.origin.Host: {os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN")},
	})
	if err != nil {
		say(stdout, "ORIGIN-COPY CANNOT READ: %v\n", err)
		return 2
	}

	c.src = newClient(*timeout, os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN"))
	c.dst = newClient(*timeout, os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN"))
	results := make([]copied, len(refs))
	slots := make(chan struct{}, *parallel)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i] = c.one(ref)
		}()
	}
	wg.Wait()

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

// one copies ref when the origin has nothing under its tag, or has ghcr's index
// without the image it names. It judges nothing: what it leaves as it is
// (another digest under the tag, an image ghcr lacks) origin-has names.
func (c *copier) one(ref string) copied {
	if !strings.HasPrefix(ref, firstParty) {
		return copied{line: fmt.Sprintf("CANNOT READ %s: not a first-party image (%s...)", ref, firstParty), code: 2}
	}
	_, path, reference := splitRef(ref)
	have, err := pull(c.src, c.ghcr.String(), path, reference)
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
	got, err := pull(c.dst, c.origin.String(), path, reference)
	switch {
	case err != nil:
		return copied{line: fmt.Sprintf("CANNOT READ %s: the origin %s: %v", ref, c.origin, err), code: 2}
	case got.status == http.StatusNotFound && (!got.inChild || got.index == have.index):
		// Absent, or ghcr's own index without its image: copy.
	case got.status == http.StatusNotFound || got.status == http.StatusOK:
		if got.status == http.StatusOK && got.image == have.image && got.index == have.index {
			return copied{}
		}
		return copied{line: fmt.Sprintf("LEFT %s: the origin's tag carries another digest than ghcr's %s, and a tag is never overwritten here", ref, digest)}
	default:
		return copied{line: fmt.Sprintf("CANNOT READ %s: the origin %s answered http=%d", ref, c.origin, got.status), code: 2}
	}
	words, err := c.skopeo(path, reference, digest)
	if err != nil {
		return copied{line: fmt.Sprintf("COPY FAILED %s: %v: %s", ref, err, words), code: 1}
	}
	return copied{line: fmt.Sprintf("COPIED %s %s", ref, digest), wrote: true}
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
	out, err := exec.CommandContext(context.Background(), "skopeo", args...).CombinedOutput() //nolint:gosec // G204: no shell; the refs are read from this repository's own charts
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
