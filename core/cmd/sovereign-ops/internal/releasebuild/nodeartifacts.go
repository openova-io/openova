package releasebuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
	"sigs.k8s.io/yaml"
)

// nodeContentManifest pins the address and the SHA-256 of every upstream file
// a node carries or fetches. It is the one list of them: the node artifacts
// are read from it, so a new version changes there alone.
const nodeContentManifest = "infra/node-content/manifest.yaml"

// nodeFiles are the files a first boot asks a registry for (oci_fetch of the
// cloud-init templates and of the package firstboot): the name of the input in
// nodeContentManifest and the name the first boot asks for. The tag is the
// version in the input's address (nodeFileTag). A first boot that consumes the
// origin asks for the three install files. One of an independent Sovereign asks
// the own registry for all six, so that it needs no address on the internet.
var nodeFiles = []struct{ input, name string }{
	{"cilium-chart", "cilium-chart"},
	{"flux-install", "flux-install"},
	{"gateway-api-crds", "gateway-api-experimental-install"},
	{"helm", "helm"},
	{"k3s", "k3s"},
	{"k3s-install-script", "k3s-install"},
}

// nodeFile is one install file as the release publishes it.
type nodeFile struct{ name, tag, url, sha256 string }

var (
	versionRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+|\+[0-9A-Za-z.]+)?$`)
	// archiveRe finds the version in the name of an archive.
	archiveRe = regexp.MustCompile(`/[a-z]+-(v?[0-9]+\.[0-9]+\.[0-9]+)(-linux-amd64\.tar\.gz|\.tgz)$`)
)

// nodeFileTag is the version of an upstream address as a tag: its path element
// that is a version, with - for the + a tag cannot hold, else the version in
// the name of the archive it ends with.
func nodeFileTag(url string) string {
	for _, p := range strings.Split(url, "/") {
		if p = strings.ReplaceAll(p, "%2B", "+"); versionRe.MatchString(p) {
			return strings.ReplaceAll(p, "+", "-")
		}
	}
	if m := archiveRe.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// readNodeFiles reads the nodeFiles of the manifest b.
func readNodeFiles(b []byte) ([]nodeFile, error) {
	var m struct {
		Inputs []struct{ Name, URL, SHA256 string } `json:"inputs"`
	}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", nodeContentManifest, err)
	}
	var out []nodeFile
	for _, want := range nodeFiles {
		f := nodeFile{name: want.name}
		for _, in := range m.Inputs {
			if in.Name == want.input {
				f.url, f.sha256, f.tag = in.URL, in.SHA256, nodeFileTag(in.URL)
			}
		}
		if f.tag == "" || !digestRe.MatchString("sha256:"+f.sha256) {
			return nil, fmt.Errorf("%s: the input %s needs an address that names its version, and a sha256", nodeContentManifest, want.input)
		}
		out = append(out, f)
	}
	return out, nil
}

// nodeArtifacts downloads each install file, checks it against its pinned
// SHA-256, puts it into the layout as <REGISTRY_PATH_NODE_ARTIFACTS>/<name>:<tag>
// and returns the lines of release.yaml.
func nodeArtifacts(ctx context.Context, d deps, tree string, v map[string]string, lay *layout) ([]release.Artifact, error) {
	b, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(nodeContentManifest))) // #nosec G304 -- a file of the commit
	if err != nil {
		return nil, fmt.Errorf("the install files of a first boot: %w", err)
	}
	files, err := readNodeFiles(b)
	if err != nil {
		return nil, err
	}
	var out []release.Artifact
	for _, f := range files {
		b, err := d.download(ctx, f.url)
		if err != nil {
			return nil, fmt.Errorf("the install file %s: %w", f.name, err)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f.sha256 {
			return nil, fmt.Errorf("the install file %s: %s has the sha256 %x, %s pins %s", f.name, f.url, sum, nodeContentManifest, f.sha256)
		}
		p := v["REGISTRY_PATH_NODE_ARTIFACTS"] + "/" + f.name
		digest, err := lay.file(b, p, f.tag)
		if err != nil {
			return nil, err
		}
		out = append(out, release.Artifact{Path: p, Digest: digest, Kind: release.KindNodeArtifact, Tags: []string{f.tag}})
	}
	return out, nil
}

// maxDownload is more than any file of a first boot holds; the largest, the
// k3s program, has about 75 MiB.
var maxDownload int64 = 256 << 20

// Download reads the file at url, asked again as a registry is
// (imageorigin.Asker.Do).
func (rs *resolver) Download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := rs.Do(req)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	err = errors.Join(err, resp.Body.Close())
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	if int64(len(b)) > maxDownload {
		return nil, fmt.Errorf("%s is larger than %d bytes", url, maxDownload)
	}
	return b, err
}
