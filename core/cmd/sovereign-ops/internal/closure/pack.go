package closure

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// fluxContent is the media type of the one layer of a Flux artifact, which
// the release builder writes for the kit and each provider pack.
const fluxContent = "application/vnd.cncf.flux.content.v1.tar+gzip"

// packRepo is the Git repository of --pack-repo, on the Sovereign's Gitea:
// <base>/<owner>/<name>, with the login of --git-credentials.
type packRepo struct {
	url, base, owner, name string
	packPath               string // --pack-path, the Sovereign's own pack, or "" when the release lists one
	login                  string // base64 user:password
	git                    string // the git program
	client                 *http.Client
}

func newPackRepo(address, packPath, login, git string) (*packRepo, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("--pack-repo %q is not an http or https address of a Git repository", address)
	}
	if u.User != nil {
		return nil, errors.New("--pack-repo carries a login: the login comes from --git-credentials only")
	}
	p := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	dir, name := path.Split(p)
	prefix, owner := path.Split(strings.TrimSuffix(dir, "/"))
	if owner == "" || name == "" {
		return nil, fmt.Errorf("--pack-repo %q does not end in /<owner>/<repository>", address)
	}
	if login == "" {
		return nil, errors.New("--pack-repo needs --git-credentials")
	}
	// Proxy nil and the system's authorities, as for the registries: the Gitea
	// API is dialled directly, verified, and an https address is never
	// followed to plain http.
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	client := &http.Client{Transport: tr, Timeout: 60 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if u.Scheme == "https" && req.URL.Scheme != "https" {
			return fmt.Errorf("a redirect to %s: %w", req.URL.Redacted(), errLeavesTLS)
		}
		return nil
	}}
	return &packRepo{url: address, base: u.Scheme + "://" + u.Host + strings.TrimSuffix(prefix, "/"), owner: owner, name: name,
		packPath: packPath, login: login, git: git, client: client}, nil
}

// pushPack pushes the provider packs of the release, read from --to, as the
// tag v<version> of the pack repository. A Workspace names its module as
// //infra/providers/<pack>/<folder> (contract C6), the path it has in the source
// tree, and an artifact holds its files from the pack's own folder: so each
// pack goes back to infra/providers/<pack>. The tag never moves, therefore it
// holds every pack of the release, for a Sovereign of more than one provider.
// The Sovereign's own pack (packPath) must be one of them.
func (o Options) pushPack(ctx context.Context, rel *release.Release) (string, error) {
	p := o.Pack
	var all []release.Artifact
	var names []string
	own := 0
	for _, a := range rel.Artifacts {
		if a.Kind != release.KindProviderPack {
			continue
		}
		all, names = append(all, a), append(names, a.Path)
		if p.packPath == "" || a.Path == p.packPath {
			own++
		}
	}
	if own != 1 {
		return "", fmt.Errorf("--pack-repo: the release %s lists the provider packs [%s]; --pack-path %q must name one of them",
			rel.Version, strings.Join(names, " "), p.packPath)
	}
	tag := "v" + rel.Version
	if err := p.ensure(ctx); err != nil {
		return "", err
	}
	if ok, err := p.tagExists(ctx, tag); err != nil {
		return "", err
	} else if ok {
		return p.present(tag), nil
	}
	tmp, err := os.MkdirTemp(o.TempDir, "pack-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	tree := filepath.Join(tmp, "tree")
	// Side by side: a mirror that fills itself starts on every pack at once, and
	// the run waits for the slowest instead of for one after another.
	pushed, errs := make([]string, len(all)), make([]error, len(all))
	var wg sync.WaitGroup
	for i, a := range all {
		pushed[i] = a.Path + "@" + a.Digest
		wg.Go(func() {
			errs[i] = o.extractPack(ctx, a, filepath.Join(tree, "infra", "providers", path.Base(a.Path)))
		})
	}
	wg.Wait()
	if bad := slices.DeleteFunc(errs, func(err error) bool { return err == nil }); len(bad) > 0 {
		return "", failedArtifacts(fmt.Sprintf("%d of %d provider packs were not read", len(bad), len(all)), bad)
	}
	msg := fmt.Sprintf("provider packs %s of the release %s", strings.Join(pushed, ", "), rel.Version)
	// add -A -f: every file of the pack, whatever a .gitignore of the pack names.
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A", "-f"}, {"commit", "-q", "-m", msg}} {
		if out, err := p.run(ctx, tree, args...); err != nil {
			return "", fmt.Errorf("--pack-repo: git %s: %w: %s", args[0], err, out)
		}
	}
	if out, err := p.run(ctx, tree, "push", "-q", p.url, "HEAD:refs/tags/"+tag); err != nil {
		return "", remoteFailed("push "+p.url, out, err)
	}
	sha, err := p.run(ctx, tree, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("--pack-repo: git rev-parse: %w: %s", err, sha)
	}
	return fmt.Sprintf("pack repository %s: pushed %s as the tag %s (commit %s)", p.url, strings.Join(pushed, ", "), tag, strings.TrimSpace(sha)), nil
}

// run runs git with the login as an HTTP header given through the
// environment (never on the command line, never in the address), a fixed
// identity and fixed dates, so one pack always gives one commit. The answer is
// the standard output alone, because git exits 0 with a warning on the standard
// error; of a run that failed it is both, because the reason stands there.
func (p *packRepo) run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, p.git, args...) // #nosec G204 -- git with fixed subcommands and the address of --pack-repo
	cmd.Dir = dir
	cmd.Env = gitEnv(os.Environ(), p.login, strings.HasPrefix(p.url, "https://"))
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(out.String() + "\n" + errs.String()), err
	}
	return strings.TrimSpace(out.String()), nil
}

// gitEnv is the environment of git: the process's without GIT_SSL_NO_VERIFY
// and without a configuration given through the environment
// (GIT_CONFIG_PARAMETERS, GIT_CONFIG_*), which could switch the certificate
// check off or name a proxy; then this command's configuration, which no
// repository's own overrides: the certificate is always checked
// (http.sslVerify) and no proxy is used (an empty http.proxy). For an https
// address plain http is not allowed at all (protocol.http.allow), so no
// redirect leads the login out of TLS. The default excludes file of the
// user ($HOME/.config/git/ignore) is not read (core.excludesFile).
func gitEnv(environ []string, login string, https bool) []string {
	env := []string{}
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_SSL_NO_VERIFY" || strings.HasPrefix(k, "GIT_CONFIG") || k == "GIT_ALLOW_PROTOCOL" {
			continue
		}
		env = append(env, kv)
	}
	allowHTTP := "always"
	if https {
		allowHTTP = "never"
	}
	date := "2000-01-01T00:00:00+0000"
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=7", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+login,
		"GIT_CONFIG_KEY_1=commit.gpgSign", "GIT_CONFIG_VALUE_1=false", "GIT_CONFIG_KEY_2=core.hooksPath", "GIT_CONFIG_VALUE_2=/dev/null",
		"GIT_CONFIG_KEY_3=http.sslVerify", "GIT_CONFIG_VALUE_3=true", "GIT_CONFIG_KEY_4=http.proxy", "GIT_CONFIG_VALUE_4=",
		"GIT_CONFIG_KEY_5=protocol.http.allow", "GIT_CONFIG_VALUE_5="+allowHTTP, "GIT_CONFIG_KEY_6=core.excludesFile", "GIT_CONFIG_VALUE_6=/dev/null",
		"GIT_AUTHOR_NAME=sovereign-ops closure-copy", "GIT_AUTHOR_EMAIL=closure-copy@sovereign-ops.invalid", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=sovereign-ops closure-copy", "GIT_COMMITTER_EMAIL=closure-copy@sovereign-ops.invalid", "GIT_COMMITTER_DATE="+date)
}

// ensure creates the repository through the Gitea API when it is absent,
// with the settings the install gives it (private, a first commit on main).
func (p *packRepo) ensure(ctx context.Context) error {
	api := p.base + "/api/v1"
	code, err := p.api(ctx, http.MethodGet, api+"/repos/"+p.owner+"/"+p.name, nil)
	if err != nil || code == http.StatusOK {
		return err
	}
	if code != http.StatusNotFound {
		return answered(code, "--pack-repo: GET %s/repos/%s/%s answered HTTP %d", api, p.owner, p.name, code)
	}
	body, _ := json.Marshal(map[string]interface{}{"name": p.name, "private": true, "auto_init": true, "default_branch": "main"})
	if code, err = p.api(ctx, http.MethodPost, api+"/orgs/"+p.owner+"/repos", body); err != nil {
		return err
	}
	if code != http.StatusCreated && code != http.StatusConflict {
		return answered(code, "--pack-repo: the repository %s/%s is absent and POST %s/orgs/%s/repos answered HTTP %d", p.owner, p.name, api, p.owner, code)
	}
	return nil
}

func (p *packRepo) api(ctx context.Context, method, u string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Basic "+p.login)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req) // #nosec G107 -- the Gitea of --pack-repo
	if err != nil {
		var verify *tls.CertificateVerificationError
		refused := errors.As(err, &verify) || errors.Is(err, errLeavesTLS)
		err = fmt.Errorf("--pack-repo: %s %s: %w", method, u, err)
		if refused {
			return 0, err
		}
		return 0, ops.Transient(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// extractPack writes the files of the provider pack a, read from --to, under
// dir. Only regular files are written, never outside dir; a path with a part
// named .git refuses the pack.
func (o Options) extractPack(ctx context.Context, a release.Artifact, dir string) error {
	b, _, _, err := o.To.manifest(ctx, o.at(a.Path), a.Digest)
	if err != nil {
		return err
	}
	var m struct {
		Layers []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.Layers) != 1 || m.Layers[0].MediaType != fluxContent {
		return fmt.Errorf("the provider pack %s@%s is not a Flux artifact of one %s layer", a.Path, a.Digest, fluxContent)
	}
	blob, err := o.To.fetchBlob(ctx, o.at(a.Path), m.Layers[0].Digest, o.TempDir)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(blob) }()
	f, err := os.Open(filepath.Clean(blob))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the provider pack %s@%s: %w", a.Path, a.Digest, err)
	}
	tr, n := tar.NewReader(zr), 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the provider pack %s@%s: %w", a.Path, a.Digest, err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		name := path.Clean(h.Name)
		if h.Typeflag != tar.TypeReg || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("the provider pack %s@%s holds %q, which is not a regular file inside the pack", a.Path, a.Digest, h.Name)
		}
		for _, part := range strings.Split(name, "/") {
			if strings.EqualFold(part, ".git") { // at any depth: git would leave it out of the push without a word
				return fmt.Errorf("the provider pack %s@%s holds %q, a path with a part named .git, which git does not push: refused", a.Path, a.Digest, h.Name)
			}
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) // #nosec G304 -- a path checked to lie inside dir
		if err != nil {
			return err
		}
		_, cerr := io.Copy(out, io.LimitReader(tr, h.Size)) // #nosec G110 -- the layer is of the digest a signed bill names
		if err := errors.Join(cerr, out.Close()); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("the provider pack %s@%s holds no file", a.Path, a.Digest)
	}
	return nil
}
