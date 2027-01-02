package releasebuild

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
)

// run starts a program and returns its standard output; a failure carries
// the end of its standard error.
func run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- git or helm with arguments of the build
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		return nil, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, msg)
	}
	return out.Bytes(), nil
}

// helmPull fetches the chart r into a new folder under dst and returns the
// chart's folder. It pulls at the registry the chart is published on, by the
// digest when r has one. For a pull by digest helm also makes a folder named
// after the last part of the reference, digest and all, and leaves it empty.
func helmPull(bin string) func(ctx context.Context, r ref, dst string) (string, error) {
	return func(ctx context.Context, r ref, dst string) (string, error) {
		host, repo, err := imageorigin.Origin(fluxsource.ParentRegistry, nil, r.Host, r.Repo)
		if err != nil {
			return "", err
		}
		at, version := "", []string{"--version", r.Tag}
		if r.Digest != "" {
			at, version = "@"+r.Digest, nil
		}
		args := append([]string{"pull", "oci://" + host + "/" + repo + at}, version...)
		if _, err := run(ctx, bin, append(args, "--untar", "--untardir", dst)...); err != nil {
			return "", err
		}
		if at != "" {
			// Remove takes an empty folder alone; one that stays is counted below.
			_ = os.Remove(filepath.Join(dst, path.Base(repo)+at))
		}
		entries, err := os.ReadDir(dst)
		if err != nil || len(entries) != 1 || !entries[0].IsDir() {
			return "", fmt.Errorf("helm pull of %s did not write one chart folder into %s", r, dst)
		}
		return filepath.Join(dst, entries[0].Name()), nil
	}
}

// gatewayV1 is served before bp-cilium installs (bp-gateway-api installs it first), and the
// Cilium 1.20 chart refuses to render without these seven kinds (templates/gateway-api-kinds-required.yaml).
const gatewayV1 = "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway," +
	"gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute," +
	"gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"

// helmTemplate renders a chart folder with helm template, with the values
// file when it is not empty, on a cluster of the Kubernetes version kube
// (readK3s) that serves gatewayV1. Without a version helm assumes the one it was
// built with, so a render that names none is refused.
func helmTemplate(bin string) func(ctx context.Context, kube, dir, release, namespace, values string) ([]byte, error) {
	return func(ctx context.Context, kube, dir, release, namespace, values string) ([]byte, error) {
		if kube == "" {
			return nil, fmt.Errorf("the render of %s names no Kubernetes version", dir)
		}
		args := []string{"template", release, dir, "--namespace", namespace, "--include-crds", "--kube-version", kube, "--api-versions", gatewayV1}
		if values != "" {
			args = append(args, "--values", values)
		}
		return run(ctx, bin, args...)
	}
}

// extract writes the files of commit in the git checkout repo that keep
// selects into dst, and returns the full commit name and its commit time.
// It reads the object store only: the checkout is never written.
func extract(ctx context.Context, git, repo, commit, dst string, keep func(name string) bool) (string, string, error) {
	out, err := run(ctx, git, "-C", repo, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	if err != nil {
		return "", "", err
	}
	sha := strings.TrimSpace(string(out))
	if out, err = run(ctx, git, "-C", repo, "show", "-s", "--format=%cI", sha); err != nil {
		return "", "", err
	}
	created := strings.TrimSpace(string(out))
	if out, err = run(ctx, git, "-C", repo, "ls-tree", "-r", "-z", "--name-only", sha); err != nil {
		return "", "", err
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" && keep(p) {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return "", "", fmt.Errorf("commit %s holds no file the build reads", sha)
	}
	if out, err = run(ctx, git, append([]string{"-C", repo, "archive", "--format=tar", sha, "--"}, paths...)...); err != nil {
		return "", "", err
	}
	return sha, created, untar(bytes.NewReader(out), dst)
}

func untar(r io.Reader, dst string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag != tar.TypeReg || strings.HasPrefix(name, "../") || path.IsAbs(name) {
			continue
		}
		p := filepath.Join(dst, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		mode := os.FileMode(0o640)
		if h.Mode&0o111 != 0 {
			mode = 0o750
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) // #nosec G304 -- a path inside dst
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(tr, h.Size)); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
}
