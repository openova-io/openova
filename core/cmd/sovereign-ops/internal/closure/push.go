package closure

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const pushUsage = "usage: pack-push"

// The files clusters/_template/release-sync/pack-push.yaml mounts: the login
// of the local Gitea (username, password) and the optional Docker
// configuration with the login of the region's own registry.
const (
	pushGitLogin      = "/var/run/pack-push/gitea"
	pushRegistryLogin = "/var/run/pack-push/registry/config.json"
)

// PackMain runs `sovereign-ops pack-push`: it brings the pack repository of
// the Sovereign's Gitea (GITOPS_REPO_URL) to the state "holds the provider
// packs of the running release, each under infra/providers/<pack>, as the tag
// GITOPS_REVISION", the address every remote Workspace module names (contract C6).
//
// It is level-triggered: each run compares the repository with the running
// release and pushes only when the tag is absent, so a repeated run writes
// nothing and reads no registry. The release is read by its exact version,
// never through a channel, and its bill of materials is verified with the
// release key. The packs come from the registry the Sovereign consumes
// (SOVEREIGN_CONSUME): the origin until the cutover, its own after it, so the
// repository is filled before the cutover too. The running release may be a
// candidate, whose version has no tag before its promotion: see candidateKit.
// A candidate may be read through a mirror that fills itself, so a file it does
// not serve yet is waited for: see registry.read.
// Only the writer region pushes; its Gitea carries the repository to the others.
func PackMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New(pushUsage)
	}
	return packPush(ctx, os.Getenv, pushGitLogin, pushRegistryLogin, stderr)
}

func packPush(ctx context.Context, getenv func(string) string, gitLogin, registryLogin string, stderr io.Writer) ([]string, error) {
	version := getenv("RELEASE_RUNNING_VERSION")
	if version == "" {
		return []string{"no running release is recorded yet (RELEASE_RUNNING_VERSION is empty); nothing pushed"}, nil
	}
	writer, region := getenv("SOVEREIGN_WRITER_REGION_ID"), getenv("SOVEREIGN_REGION_CANONICAL_LABEL")
	if writer != "" && region != "" && writer != region {
		return []string{fmt.Sprintf("the region %s is not the writer region %s; nothing pushed", region, writer)}, nil
	}
	for _, k := range []string{"GITOPS_REPO_URL", "GITOPS_REVISION", "PROVIDER_OVERLAY_PATH", "REGISTRY_PATH_PROVIDER_PACKS", "REGISTRY_PATH_RELEASE"} {
		if getenv(k) == "" {
			return nil, fmt.Errorf("%s is empty: pack-push cannot name the pack or its repository", k)
		}
	}
	tag := "v" + version
	if rev := getenv("GITOPS_REVISION"); rev != tag {
		return nil, fmt.Errorf("GITOPS_REVISION is %q and the running release is %s: the Workspaces would not read the tag %s", rev, version, tag)
	}
	login, err := loginDir(gitLogin)
	if err != nil {
		return nil, err
	}
	packPath := getenv("REGISTRY_PATH_PROVIDER_PACKS") + "/" + path.Base(getenv("PROVIDER_OVERLAY_PATH"))
	repo, err := newPackRepo(getenv("GITOPS_REPO_URL"), packPath, login, "git")
	if err != nil {
		return nil, err
	}
	if err := repo.ensure(ctx); err != nil {
		return nil, err
	}
	if ok, err := repo.tagExists(ctx, tag); err != nil {
		return nil, err
	} else if ok {
		return []string{repo.present(tag)}, nil
	}

	key, err := parseKey(getenv("RELEASE_PUBLIC_KEY_B64"))
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "pack-push-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	kit, err := candidateKit(getenv)
	if err != nil {
		return nil, err
	}
	var src *registry
	var cand *candidate
	if kit != nil {
		cand = candidateOf(getenv("RELEASE_VERSION"), kit)
		src, err = originRegistry(getenv, kit.Host, kit.Scheme, tmp)
	} else {
		src, err = consumedRegistry(getenv, registryLogin, tmp)
	}
	if err != nil {
		return nil, err
	}
	if kit != nil {
		src.fill = stderr
	}
	// To is the registry pushPack reads the pack from; this run copies nothing.
	o := Options{Version: version, To: src, ReleasePath: getenv("REGISTRY_PATH_RELEASE"), Candidate: cand, Key: key, Pack: repo,
		Workers: Workers, Attempts: Attempts, TempDir: tmp, Log: stderr}
	rel, _, err := o.readRelease(ctx, src)
	if err != nil {
		return nil, err
	}
	line, err := o.pushPack(ctx, rel)
	if err != nil {
		return nil, err
	}
	return []string{line}, nil
}

// candidateForm is the form of the id of a candidate of the release train
// (core/controllers/pkg/upstream, IsCandidateID; a test compares the two).
var candidateForm = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)

// candidateKit is the address of the kit (CATALOG_URL) of a Sovereign that was
// made from a candidate and still consumes the origin, else nil. The parent
// hands the environment the candidate's id as RELEASE_VERSION and the kit's
// repository as CATALOG_URL. The bill of materials and the packs lie beside
// that kit, under the same id; the release repository gains the version only
// with the promotion, and the candidate stays as it is after it.
func candidateKit(getenv func(string) string) (*url.URL, error) {
	raw := getenv("CATALOG_URL")
	if getenv("SOVEREIGN_CONSUME") != "origin" || raw == "" || !candidateForm.MatchString(getenv("RELEASE_VERSION")) {
		return nil, nil
	}
	return kitAddress("CATALOG_URL", raw)
}

// kitAddress reads raw, the value of name, as the address of a candidate's kit.
func kitAddress(name, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || path.Dir(strings.Trim(u.Path, "/")) == "." {
		return nil, fmt.Errorf("%s is %q, not the address <http|https>://<host>/<repository>/<kit> of the candidate's kit", name, raw)
	}
	return u, nil
}

// candidateOf is the candidate id, staged beside kit.
func candidateOf(id string, kit *url.URL) *candidate {
	return &candidate{repo: path.Dir(strings.Trim(kit.Path, "/")), id: id}
}

// consumedRegistry is the registry SOVEREIGN_CONSUME names: the origin, read
// without a login, or the region's own, with its login when one is mounted.
func consumedRegistry(getenv func(string) string, loginFile, dir string) (*registry, error) {
	switch consume := getenv("SOVEREIGN_CONSUME"); consume {
	case "origin":
		return originRegistry(getenv, getenv("ORIGIN_REGISTRY_HOST"), getenv("ORIGIN_REGISTRY_SCHEME"), dir)
	case "local":
		host, login := getenv("LOCAL_REGISTRY_HOST"), ""
		if _, err := os.Stat(loginFile); err == nil {
			logins, err := loginsOf([]string{loginFile})
			if err != nil {
				return nil, err
			}
			login = logins[host]
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("the login of %s: %w", host, err)
		}
		return newRegistry(host, "https", "", login)
	default:
		return nil, fmt.Errorf("SOVEREIGN_CONSUME is %q, want origin or local", consume)
	}
}

// originRegistry is a registry of the origin, read without a login; the CA of
// the origin (ORIGIN_REGISTRY_CA_B64) is trusted when one is given.
func originRegistry(getenv func(string) string, host, scheme, dir string) (*registry, error) {
	ca := ""
	if b64 := getenv("ORIGIN_REGISTRY_CA_B64"); b64 != "" {
		pem, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("ORIGIN_REGISTRY_CA_B64 is not base64: %w", err)
		}
		ca = filepath.Join(dir, "origin-ca.pem")
		if err := os.WriteFile(ca, pem, 0o600); err != nil {
			return nil, err
		}
	}
	return newRegistry(host, scheme, ca, "")
}

// tagExists tells whether the repository holds the tag.
func (p *packRepo) tagExists(ctx context.Context, tag string) (bool, error) {
	out, err := p.run(ctx, "", "ls-remote", "--tags", p.url, "refs/tags/"+tag)
	if err != nil {
		return false, remoteFailed("ls-remote "+p.url, out, err)
	}
	for line := range strings.Lines(out) {
		if strings.HasSuffix(strings.TrimSpace(line), "\trefs/tags/"+tag) {
			return true, nil
		}
	}
	return false, nil
}

// remoteFailed is the error of a git command that speaks with the repository.
// Git gives one exit code for a server that restarts, a connection that breaks
// and a refusal, so a retry may change it: the caller asks again a few times.
// A git that did not run at all is not changed by a retry.
func remoteFailed(what, out string, err error) error {
	failed := fmt.Errorf("--pack-repo: git %s: %w: %s", what, err, out)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return ops.Transient(failed)
	}
	return failed
}

func (p *packRepo) present(tag string) string {
	return fmt.Sprintf("pack repository %s: the tag %s exists; nothing pushed", p.url, tag)
}

// answered is the error of an answer of the Gitea API that is not the wanted
// one: a retry may change a 5xx (a Gitea that still starts), a 429 (too many
// requests) and a 408 (a request that took too long), no other answer.
func answered(code int, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout {
		return ops.Transient(err)
	}
	return err
}
