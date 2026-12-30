// release_version.go — which release a create installs (SOV-510).
//
// A new Sovereign's catalogue is the kit artifact of one release: an OCI
// artifact that the release key signs and that its first boot verifies before
// Flux applies anything (the OCIRepository catalog of the shared first-boot
// template). The parent decides which release, ONCE, when the deployment is
// created, and keeps it on the deployment (Request.ReleaseVersion): the
// request's releaseVersion when it names one, else the release the parent
// itself runs (RELEASE_RUNNING_VERSION of its ConfigMap
// flux-system/sovereign-release), else the create is refused. An install never
// follows a channel: it is reproducible from its record.
//
// releaseVersion has two forms (upstream.IsReleaseVersion and
// upstream.IsCandidateID). A release version is read from the release
// repository, REGISTRY_PATH_RELEASE. A candidate id of the release train is
// read from the candidates repository, and only on a parent set to read it
// (CATALYST_RELEASE_CANDIDATES, off by default): elsewhere it is refused,
// even though its signature verifies. For a candidate the parent writes the
// address of that repository into the child's variables document as the kit
// key CATALOG_URL: the address it read itself, or, when the child cannot sign
// in there, the one at the child's origin registry (catalogAtOrigin).
//
// Before it accepts, the parent reads what the registry holds: the kit's
// manifest at the tag (its digest), and the cosign signature stored beside it
// (the tag sha256-<hex>.sig): a simple-signing payload that names that digest
// and an ECDSA signature over the payload, which must verify with the release
// key. A version the registry does not hold, a kit with no signature, and a
// kit signed only by another key are refused, each with its own sentence. It
// never builds anything again: it verifies by digest what is there.
package provisioner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// CatalogKitKey is the kit key that names, for one child, the repository its
// first boot reads the kit artifact from, <scheme>://<host>/<path>. Only the
// parent writes it (a create request cannot set it: it is no settable kit key).
const CatalogKitKey = "CATALOG_URL"

// catalogAtOrigin is the address at which the child of v reads the kit that
// catalog names at the registry host of its parent. That registry asks for a
// login, and the child has none at first boot: the Secret with it comes from
// the kit. So the child reads the kit where it reads every other name of host,
// at its origin address and through the proxy project of host, which answers
// without a login. An address at another registry, or at one without a proxy
// project, stays as it is.
func catalogAtOrigin(catalog, host string, v upstream.Variables) string {
	path, atHost := strings.CutPrefix(catalog, "https://"+host+"/")
	project, origin := v.ProxyProjects[host], v.OriginProxyEndpoints[host]
	if !atHost || project == "" || origin == "" {
		return catalog
	}
	return origin + "/" + project + "/" + path
}

// ReleaseSource is where this parent reads the release a create installs.
type ReleaseSource struct {
	// Scheme, Host and ReleasePath: the registry and the release repository
	// the child reads (its REGISTRY_SCHEME, REGISTRY_HOST and
	// REGISTRY_PATH_RELEASE). The kit of release V is
	// <Host>/<ReleasePath>/catalyst-kit:V.
	Scheme, Host, ReleasePath string
	// CandidatesPath is the candidates repository of the release train on
	// the same registry; empty: this parent reads no candidate.
	CandidatesPath string
	// PublicKey is the PEM of the release key, the key the child receives.
	PublicKey []byte
	// Running returns the release this parent runs, "" when it runs none,
	// and an error when that cannot be read. Nil: it cannot be read.
	Running func(ctx context.Context) (string, error)
	Client  *http.Client
	// User and Password, when User is set, sign in to the token realm the
	// registry names, for a registry that keeps the release private. Neither
	// is ever part of an error of this source.
	User, Password string
}

// Releases is the source of this process, set by cmd/api (release_wire.go).
// Nil (a handler built without it in a test) leaves a request as it came.
var Releases *ReleaseSource

// RunningRelease reads the release this parent runs: RELEASE_RUNNING_VERSION
// of its ConfigMap flux-system/sovereign-release, which only the kit artifact
// it was installed from writes. Only an absent ConfigMap is no release: a
// parent installed from Git runs none. Every other state in which the version
// cannot be established is an error naming why: no in-cluster client, a read
// that fails, and a ConfigMap that exists without a value (no data, no key,
// an empty or blank value). Whether the parent runs a release is then not
// known, and not known is never answered as none. Resolve refuses a value of
// neither form of releaseVersion the same way.
func RunningRelease(cs kubernetes.Interface) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if cs == nil {
			return "", errors.New("this process has no client of its own cluster, so the ConfigMap flux-system/sovereign-release cannot be read")
		}
		cm, err := cs.CoreV1().ConfigMaps("flux-system").Get(ctx, "sovereign-release", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		v := strings.TrimSpace(cm.Data["RELEASE_RUNNING_VERSION"])
		if v == "" {
			return "", errors.New("the ConfigMap flux-system/sovereign-release holds no RELEASE_RUNNING_VERSION")
		}
		return v, nil
	}
}

// releasePullUser is the user name of the pull login a parent holds for the
// registry of its releases, the one opentofu/docker-credential-catalyst-ghcr
// signs in with.
const releasePullUser = "openova-bot"

// NewReleaseSource is the source of a parent described by legacyOwnVariables:
// the registry and the release repository its children read, the committed
// release key, the candidates repository candidates ("" for none), the pull
// token the parent holds for that registry (blank: it reads without a login)
// and the reader of the release it runs.
func NewReleaseSource(candidates, pullToken string, running func(ctx context.Context) (string, error)) *ReleaseSource {
	_, own, _ := legacyOwnVariables("https://console.parent.invalid")
	key, _ := base64.StdEncoding.DecodeString(upstream.ReleasePublicKeyB64())
	s := &ReleaseSource{Scheme: "https", Host: own.LocalRegistryHost, ReleasePath: own.PathRelease, CandidatesPath: strings.Trim(strings.TrimSpace(candidates), "/"),
		PublicKey: key, Running: running, Client: &http.Client{Timeout: 30 * time.Second}}
	if pullToken = strings.TrimSpace(pullToken); pullToken != "" {
		s.User, s.Password = releasePullUser, pullToken
	}
	return s
}

// ReleaseRefusal is a create the release check refuses: the HTTP status, a
// stable code and the sentence that says why.
type ReleaseRefusal struct {
	Status               int
	Code, Field, Message string
}

func (e *ReleaseRefusal) Error() string { return e.Message }

func refuse(status int, code, format string, args ...any) *ReleaseRefusal {
	return &ReleaseRefusal{Status: status, Code: code, Field: "releaseVersion", Message: fmt.Sprintf(format, args...)}
}

// Resolve decides the release req installs and checks it at the registry. On
// success req.ReleaseVersion holds it and, for a candidate, req.KitKeys holds
// CATALOG_URL, the address it was checked at (childVariables writes the one
// each region reads). On refusal req is unchanged and the error is a *ReleaseRefusal.
func (s *ReleaseSource) Resolve(ctx context.Context, req *Request) error {
	v := strings.TrimSpace(req.ReleaseVersion)
	if v == "" {
		if s.Running == nil {
			return refuse(http.StatusServiceUnavailable, "release-not-read", "the release this parent runs cannot be read (this process has no reader of it): name the release to install in releaseVersion")
		}
		r, err := s.Running(ctx)
		if err != nil {
			return refuse(http.StatusServiceUnavailable, "release-not-read", "the release this parent runs cannot be read (%v): name the release to install in releaseVersion", err)
		}
		running := strings.TrimSpace(r)
		if running == "" {
			return refuse(http.StatusBadRequest, "release-not-named", "this parent runs no release of its own (it was installed from Git): the request must name the release to install in releaseVersion")
		}
		// A running release of neither form is not known either: the request
		// did not name it, so it is no invalid field of the request.
		if !upstream.IsReleaseVersion(running) && !upstream.IsCandidateID(running) {
			return refuse(http.StatusServiceUnavailable, "release-not-read", "the release this parent runs cannot be read (RELEASE_RUNNING_VERSION of the ConfigMap flux-system/sovereign-release is %q, neither a release version nor a candidate id of the release train): name the release to install in releaseVersion", running)
		}
		v = running
	}
	repo, catalog := s.ReleasePath, ""
	switch {
	case upstream.IsReleaseVersion(v):
	case upstream.IsCandidateID(v) && s.CandidatesPath == "":
		return refuse(http.StatusBadRequest, "release-candidates-not-read", "releaseVersion %s is a candidate of the release train, and this parent does not read the candidates repository", v)
	case upstream.IsCandidateID(v):
		repo = s.CandidatesPath
		catalog = s.Scheme + "://" + s.Host + "/" + repo + "/catalyst-kit"
	default:
		return refuse(http.StatusBadRequest, "invalid-field", "releaseVersion %q is neither a release version (like 2.2.0) nor a candidate id of the release train (like 20261120T060000Z-4be7a11)", v)
	}
	manifest, err := s.verify(ctx, repo+"/catalyst-kit", v)
	if err != nil {
		return err
	}
	if req.ReleaseAfterHours != 0 {
		if err := s.knowsHold(ctx, repo+"/catalyst-kit", v, manifest); err != nil {
			return err
		}
	}
	req.ReleaseVersion = v
	if catalog != "" {
		if req.KitKeys == nil {
			req.KitKeys = map[string]string{}
		}
		req.KitKeys[CatalogKitKey] = catalog
	}
	return nil
}

// VerifyKit refuses unless the kit repo:tag at scheme://host carries a cosign
// signature that verifies with publicKey, the check Resolve makes of the kit a
// create installs; user, when set, signs in to the token realm. The error is a
// *ReleaseRefusal: the release route checks each region's kit with it.
func VerifyKit(ctx context.Context, client *http.Client, scheme, host, repo, tag, user, password string, publicKey []byte) error {
	s := &ReleaseSource{Scheme: scheme, Host: host, PublicKey: publicKey, Client: client, User: user, Password: password}
	_, err := s.verify(ctx, repo, tag)
	return err
}

const sigAnnotation = "dev.cosignproject.cosign/signature"

func digestOfBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

var digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// verify reads the kit <repo>:<tag> and its cosign signature and refuses
// unless a signature over a payload naming the kit's digest verifies with
// the release key. It returns the manifest it verified.
func (s *ReleaseSource) verify(ctx context.Context, repo, tag string) ([]byte, error) {
	where := s.Host + "/" + repo + ":" + tag
	key, err := releaseKey(s.PublicKey)
	if err != nil {
		return nil, refuse(http.StatusInternalServerError, "release-key-unreadable", "the release key of this parent cannot be read: %v", err)
	}
	c := &registryClient{s: s, repo: repo}
	status, body, hdr, err := c.get(ctx, "manifests/"+tag, true)
	switch {
	case err != nil:
		return nil, refuse(http.StatusBadGateway, "release-not-verified", "the kit %s cannot be read: %v", where, err)
	case status == http.StatusNotFound:
		return nil, refuse(http.StatusBadRequest, "release-not-in-registry", "the release %s is not in the registry: %s does not exist", tag, where)
	case status != http.StatusOK:
		return nil, refuse(http.StatusBadGateway, "release-not-verified", "the kit %s cannot be read: the registry answered %d", where, status)
	}
	manifest, digest := body, digestOfBytes(body)
	if d := hdr.Get("Docker-Content-Digest"); d != "" && d != digest {
		return nil, refuse(http.StatusBadGateway, "release-not-verified", "the kit %s: the registry names the digest %s for a manifest of digest %s", where, d, digest)
	}
	status, body, _, err = c.get(ctx, "manifests/sha256-"+strings.TrimPrefix(digest, "sha256:")+".sig", true)
	switch {
	case err != nil:
		return nil, refuse(http.StatusBadGateway, "release-not-verified", "the signature of the kit %s cannot be read: %v", where, err)
	case status == http.StatusNotFound:
		return nil, refuse(http.StatusBadRequest, "release-not-signed", "the kit %s (%s) carries no signature", where, digest)
	case status != http.StatusOK:
		return nil, refuse(http.StatusBadGateway, "release-not-verified", "the signature of the kit %s cannot be read: the registry answered %d", where, status)
	}
	var sig struct {
		Layers []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(body, &sig); err != nil || len(sig.Layers) == 0 {
		return nil, refuse(http.StatusBadRequest, "release-not-signed", "the kit %s (%s) carries no signature: its signature manifest holds none", where, digest)
	}
	for _, l := range sig.Layers {
		raw, err := base64.StdEncoding.DecodeString(l.Annotations[sigAnnotation])
		if err != nil || len(raw) == 0 || !digestForm.MatchString(l.Digest) {
			continue
		}
		status, payload, _, err := c.get(ctx, "blobs/"+l.Digest, false)
		psum := sha256.Sum256(payload)
		if err != nil || status != http.StatusOK || "sha256:"+hex.EncodeToString(psum[:]) != l.Digest {
			continue
		}
		var p struct {
			Critical struct {
				Image struct {
					Digest string `json:"docker-manifest-digest"`
				} `json:"image"`
			} `json:"critical"`
		}
		if json.Unmarshal(payload, &p) == nil && p.Critical.Image.Digest == digest && ecdsa.VerifyASN1(key, psum[:], raw) {
			return manifest, nil
		}
	}
	return nil, refuse(http.StatusBadRequest, "release-signed-by-another-key", "the kit %s (%s) is not signed by the release key of this parent", where, digest)
}

// releaseKey parses the PEM of an ECDSA public key, the kind cosign makes.
func releaseKey(p []byte) (*ecdsa.PublicKey, error) {
	b, _ := pem.Decode(p)
	if b == nil {
		return nil, fmt.Errorf("no PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	e, ok := k.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an ECDSA key")
	}
	return e, nil
}

// registryClient reads one repository of the registry of s with the
// distribution API, taking a bearer token when the registry asks for one.
type registryClient struct {
	s     *ReleaseSource
	repo  string
	token string
}

const manifestTypes = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

func (c *registryClient) get(ctx context.Context, path string, manifest bool) (int, []byte, http.Header, error) {
	u := c.s.Scheme + "://" + c.s.Host + "/v2/" + c.repo + "/" + path
	for attempt := 0; attempt < 2; attempt++ {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, nil, nil, err
		}
		if manifest {
			r.Header.Set("Accept", manifestTypes)
		}
		if c.token != "" {
			r.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := c.s.Client.Do(r)
		if err != nil {
			return 0, nil, nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if err != nil {
			return 0, nil, nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && c.token == "" && attempt == 0 {
			if c.token, err = c.bearer(ctx, resp.Header.Get("WWW-Authenticate")); err != nil {
				return 0, nil, nil, err
			}
			continue
		}
		return resp.StatusCode, body, resp.Header, nil
	}
	return http.StatusUnauthorized, nil, nil, nil
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// bearer takes a pull token from the realm a 401 names, with the login of the
// source when it has one and without a login when it has none.
func (c *registryClient) bearer(ctx context.Context, challenge string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("the registry asks for %q, not a bearer token", challenge)
	}
	p := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		p[strings.ToLower(m[1])] = m[2]
	}
	q := url.Values{"scope": {"repository:" + c.repo + ":pull"}}
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, p["realm"]+"?"+q.Encode(), nil)
	if err != nil || p["realm"] == "" {
		return "", fmt.Errorf("the registry names no token realm in %q", challenge)
	}
	if c.s.User != "" {
		r.SetBasicAuth(c.s.User, c.s.Password)
	}
	resp, err := c.s.Client.Do(r)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(bytes.TrimSpace(b), &t) != nil || t.Token+t.AccessToken == "" {
		return "", fmt.Errorf("the token realm answered %d", resp.StatusCode)
	}
	if t.Token != "" {
		return t.Token, nil
	}
	return t.AccessToken, nil
}

// releaseAnswer is the answer of AdmitRequest to an error of AdmitRelease. A
// refusal of the request is the field error of its field, HTTP 400, whose
// message starts with the refusal's code; a registry or a running release that
// cannot be read answers its own status and its sentence, prefixed the same way.
func releaseAnswer(err error) (int, error) {
	var rr *ReleaseRefusal
	if !errors.As(err, &rr) {
		return http.StatusBadGateway, err
	}
	if rr.Status != http.StatusBadRequest {
		return rr.Status, errors.New(rr.Code + ": " + rr.Message)
	}
	return http.StatusBadRequest, &providers.FieldError{Field: rr.Field, Message: rr.Code + ": " + rr.Message}
}

// AdmitRelease is the release check of a create, the last step of AdmitRequest. First the
// rule of gitopsBranch: the catalogue is no longer a Git branch, so the field
// selects nothing a Sovereign installs; it is still written to the module
// input gitops_branch, where the release train reads which candidate a
// deployment runs. A value other than the default is therefore refused unless
// it is rc/<the candidate the request names in releaseVersion>. Then, when
// this process has a release source (Releases), the release is resolved and
// checked (ReleaseSource.Resolve).
func AdmitRelease(ctx context.Context, req *Request) error {
	if b := strings.TrimSpace(req.GitopsBranch); b != "" && b != env("CATALYST_GITOPS_BRANCH", "main") && b != "rc/"+strings.TrimSpace(req.ReleaseVersion) {
		return &ReleaseRefusal{Status: http.StatusBadRequest, Code: "invalid-field", Field: "gitopsBranch",
			Message: fmt.Sprintf("gitopsBranch %s selects nothing that is installed: the catalogue is the kit artifact of releaseVersion; a request for the candidate <id> names it in releaseVersion, and gitopsBranch rc/<id> only with it", b)}
	}
	if Releases == nil {
		return nil
	}
	return Releases.Resolve(ctx, req)
}
