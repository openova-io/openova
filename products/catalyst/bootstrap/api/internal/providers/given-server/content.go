// content.go: the pinned node content, read from the registry it is published
// in. A machine of a cloud boots from an image that carries it; a machine that
// exists already gets the same bytes over the connection. Nothing of it is
// kept here: the bytes go from the registry onto the machine.

package givenserver

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	// envRepository names the repository the node content is read from, as
	// registry/path, for a parent that holds a copy in a registry of its own.
	// Empty is publishedIn, where the build of the node content publishes it
	// (.github/workflows/build-node-content.yaml).
	envRepository = "CATALYST_NODE_CONTENT_REPOSITORY"
	publishedIn   = "ghcr.io/openova-io/openova/node-content"
	// contentUser is the user name of the pull login (release_version.go),
	// which belongs to the registry of publishedIn and is shown to no other.
	contentUser = "openova-bot"
	envPull     = "CATALYST_GHCR_PULL_TOKEN" // the name of the variable, not a credential
	maxDocument = 4 << 20

	typeIndex      = "application/vnd.oci.image.index.v1+json"
	typeList       = "application/vnd.docker.distribution.manifest.list.v2+json"
	typeManifest   = "application/vnd.oci.image.manifest.v1+json"
	typeManifestV2 = "application/vnd.docker.distribution.manifest.v2+json"
	typeLayer      = "application/vnd.oci.image.layer.v1.tar+gzip"
	typeLayerV2    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

var (
	digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// repositoryForm is a registry with a dot or a port in its name, and a path.
	repositoryForm = regexp.MustCompile(`^([a-z0-9-]+(?:\.[a-z0-9-]+)+(?::[0-9]{1,5})?|[a-z0-9-]+:[0-9]{1,5})/([a-z0-9]+(?:[._/-]+[a-z0-9]+)*)$`)
	versionForm    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$`)
)

// content reads the node content of one pin.
type content struct {
	client   *http.Client
	host     string // scheme and host
	repo     string
	digest   string
	version  string
	password string
	token    string
}

// pinnedContent is the content the parent pins, which the engine also hands
// to the module.
func pinnedContent() (*content, error) {
	from := strings.TrimSpace(os.Getenv(envRepository))
	if from == "" {
		from = publishedIn
	}
	at := repositoryForm.FindStringSubmatch(from)
	if at == nil {
		return nil, fmt.Errorf("%s is %q and not registry/path", envRepository, from)
	}
	c := &content{
		client:  &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: time.Minute, TLSHandshakeTimeout: 30 * time.Second}},
		host:    "https://" + at[1],
		repo:    at[2],
		digest:  strings.TrimSpace(os.Getenv(provisioner.EnvNodeContentDigest)),
		version: strings.TrimSpace(os.Getenv(provisioner.EnvNodeContentVersion)),
	}
	if strings.HasPrefix(publishedIn, at[1]+"/") {
		c.password = strings.TrimSpace(os.Getenv(envPull))
	}
	if !digestForm.MatchString(c.digest) || !versionForm.MatchString(c.version) {
		return nil, fmt.Errorf("this parent pins no node content (%s, %s): a server that exists already gets everything from it", provisioner.EnvNodeContentDigest, provisioner.EnvNodeContentVersion)
	}
	return c, nil
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Platform  struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

// layer finds the one layer of the pinned content for the architecture.
func (c *content) layer(ctx context.Context, arch string) (string, error) {
	var doc struct {
		Manifests []descriptor `json:"manifests"`
		Config    descriptor   `json:"config"`
		Layers    []descriptor `json:"layers"`
	}
	if err := c.document(ctx, "manifests/", c.digest, &doc); err != nil {
		return "", err
	}
	if doc.Manifests != nil {
		have, digest := []string{}, ""
		for _, m := range doc.Manifests {
			if m.Platform.OS != "linux" {
				continue // an attestation, not a content
			}
			have = append(have, m.Platform.Architecture)
			if m.Platform.Architecture == arch {
				digest = m.Digest
			}
		}
		if digest == "" {
			return "", c.wrongPlatform(arch, strings.Join(have, ", "))
		}
		doc.Manifests = nil
		if err := c.document(ctx, "manifests/", digest, &doc); err != nil {
			return "", err
		}
	}
	var config struct {
		Architecture string `json:"architecture"`
	}
	if err := c.document(ctx, "blobs/", doc.Config.Digest, &config); err != nil {
		return "", err
	}
	if config.Architecture != arch {
		return "", c.wrongPlatform(arch, config.Architecture)
	}
	if len(doc.Layers) != 1 || (doc.Layers[0].MediaType != typeLayer && doc.Layers[0].MediaType != typeLayerV2) || !digestForm.MatchString(doc.Layers[0].Digest) {
		return "", fmt.Errorf("the node content %s is not one gzip layer", c.digest)
	}
	return doc.Layers[0].Digest, nil
}

func (c *content) wrongPlatform(arch, have string) error {
	return fmt.Errorf("the server is %s and the node content %s of this parent is built for %s alone: it needs a node content for %s", arch, c.version, have, arch)
}

// document reads one JSON document and holds it against its digest.
func (c *content) document(ctx context.Context, kind, digest string, into any) error {
	if !digestForm.MatchString(digest) {
		return fmt.Errorf("the node content names %q where a digest belongs", digest)
	}
	body, err := c.get(ctx, kind+digest)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxDocument))
	if err != nil {
		return fmt.Errorf("read the node content: %w", err)
	}
	if sum := sha256.Sum256(data); "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return fmt.Errorf("the registry answered other bytes than %s", digest)
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("the node content's document %s: %w", digest, err)
	}
	return nil
}

// open gives the bytes of a layer as they come; who reads them checks the sum.
func (c *content) open(ctx context.Context, digest string) (io.ReadCloser, error) {
	c.token = "" // a pull token lives for minutes, a preparation may take longer
	return c.get(ctx, "blobs/"+digest)
}

// program writes the first-boot program out of the layer. It returns nil only
// when the whole layer had its digest, so until then nobody may run what was
// written.
func (c *content) program(ctx context.Context, digest string, w io.Writer) error {
	body, err := c.open(ctx, digest)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	sum := sha256.New()
	read := io.TeeReader(body, sum)
	z, err := gzip.NewReader(read)
	if err != nil {
		return fmt.Errorf("the node content's layer: %w", err)
	}
	found := false
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the node content's layer: %w", err)
		}
		if found || h.Typeflag != tar.TypeReg || path.Clean("/"+h.Name) != programOnMachine {
			continue
		}
		found = true
		if _, err := io.CopyN(w, t, h.Size); err != nil {
			return err
		}
	}
	// What follows the last file belongs to the digest too.
	if _, err := io.Copy(io.Discard, read); err != nil {
		return fmt.Errorf("the node content's layer: %w", err)
	}
	if "sha256:"+hex.EncodeToString(sum.Sum(nil)) != digest {
		return fmt.Errorf("the registry answered other bytes than %s", digest)
	}
	if !found {
		return fmt.Errorf("the node content %s holds no %s", c.version, programOnMachine)
	}
	return nil
}

// get asks the registry, with a pull token when it wants one.
func (c *content) get(ctx context.Context, what string) (io.ReadCloser, error) {
	for {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.host+"/v2/"+c.repo+"/"+what, nil)
		if err != nil {
			return nil, err
		}
		r.Header.Set("Accept", strings.Join([]string{typeIndex, typeList, typeManifest, typeManifestV2}, ", "))
		if c.token != "" {
			// Go's client leaves it out when another host is redirected to.
			r.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := c.client.Do(r)
		if err != nil {
			return nil, fmt.Errorf("read the node content: %w", err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp.Body, nil
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || c.token != "" {
			return nil, fmt.Errorf("read the node content: the registry answered %d for %s", resp.StatusCode, what)
		}
		if c.token, err = c.bearer(ctx, resp.Header.Get("WWW-Authenticate")); err != nil {
			return nil, err
		}
	}
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// bearer takes a pull token from the realm the registry names.
func (c *content) bearer(ctx context.Context, challenge string) (string, error) {
	p := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		p[strings.ToLower(m[1])] = m[2]
	}
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") || p["realm"] == "" {
		return "", errors.New("read the node content: the registry names no place to take a pull token from")
	}
	q := url.Values{"scope": {"repository:" + c.repo + ":pull"}}
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, p["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if c.password != "" {
		r.SetBasicAuth(contentUser, c.password)
	}
	resp, err := c.client.Do(r)
	if err != nil {
		return "", fmt.Errorf("take a pull token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var t struct {
		Token  string `json:"token"`
		Access string `json:"access_token"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &t) != nil || t.Token+t.Access == "" {
		return "", fmt.Errorf("take a pull token: the registry answered %d", resp.StatusCode)
	}
	if t.Token != "" {
		return t.Token, nil
	}
	return t.Access, nil
}
