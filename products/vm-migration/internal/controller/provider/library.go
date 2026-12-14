package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Reference is an image reference by digest: host/repository@digest.
type Reference struct {
	Host       string
	Repository string
	Digest     string
}

// ParseReference splits an image reference by digest. A tag between the
// repository and the digest is dropped: the digest alone names the image.
func ParseReference(image string) (Reference, error) {
	name, digest, ok := strings.Cut(image, "@")
	if !ok || !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		return Reference{}, fmt.Errorf("image %q is not a reference by sha256 digest", image)
	}
	host, repo, ok := strings.Cut(name, "/")
	if !ok || host == "" || repo == "" {
		return Reference{}, fmt.Errorf("image %q has no registry host and repository", image)
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return Reference{Host: host, Repository: repo, Digest: digest}, nil
}

// LibraryChecker says whether the manifest of an image exists in its registry.
// It returns false and no error when the registry answers that the manifest is
// not there, and an error when it cannot tell.
type LibraryChecker interface {
	Present(ctx context.Context, ref Reference) (bool, error)
}

// manifestTypes are the manifest media types the check accepts.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Registry checks a manifest with an HTTPS HEAD request. It holds no
// credential: when the registry asks for a bearer token it asks the token
// service for an anonymous one, and only a token service on the registry's
// own host.
type Registry struct {
	HTTP *http.Client
}

// Present implements LibraryChecker.
func (r Registry) Present(ctx context.Context, ref Reference) (bool, error) {
	manifest := "https://" + ref.Host + "/v2/" + ref.Repository + "/manifests/" + ref.Digest
	status, challenge, err := r.head(ctx, manifest, "")
	if err != nil {
		return false, err
	}
	if status == http.StatusUnauthorized {
		token, err := r.anonymousToken(ctx, ref.Host, challenge)
		if err != nil {
			return false, err
		}
		if status, _, err = r.head(ctx, manifest, token); err != nil {
			return false, err
		}
	}
	switch status {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("the registry answered HTTP %d for %s", status, manifest)
}

// defaultTimeout bounds one request when the caller gives no client.
const defaultTimeout = 30 * time.Second

// client returns a copy of the caller's client, or a client with a timeout,
// that follows a redirect only on the host the request went to.
func (r Registry) client() *http.Client {
	c := &http.Client{Timeout: defaultTimeout}
	if r.HTTP != nil {
		copied := *r.HTTP
		c = &copied
	}
	c.CheckRedirect = sameHost
	return c
}

// sameHost refuses a redirect to another host or to plain HTTP: the manifest
// check and the anonymous token go only to the registry's own host.
func sameHost(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("the registry redirected 10 times")
	}
	if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("the registry redirected to %s, off its host %s", req.URL.Redacted(), via[0].URL.Host)
	}
	return nil
}

func (r Registry) head(ctx context.Context, address, token string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, address, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", manifestTypes)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate"), nil
}

// anonymousToken asks the token service a Bearer challenge names for a token
// without a credential.
func (r Registry) anonymousToken(ctx context.Context, host, challenge string) (string, error) {
	params, ok := bearerParams(challenge)
	if !ok || params["realm"] == "" {
		return "", fmt.Errorf("the registry asked for a login with challenge %q, not for a bearer token", challenge)
	}
	realm, err := url.Parse(params["realm"])
	if err != nil {
		return "", fmt.Errorf("the token service address %q: %w", params["realm"], err)
	}
	if realm.Scheme != "https" || realm.Host != host {
		return "", fmt.Errorf("the token service %q is not on the registry host %s over HTTPS", params["realm"], host)
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if v := params[k]; v != "" {
			q.Set(k, v)
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the token service answered HTTP %d", resp.StatusCode)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body); err != nil {
		return "", fmt.Errorf("the token service answer: %w", err)
	}
	if body.Token != "" {
		return body.Token, nil
	}
	if body.AccessToken != "" {
		return body.AccessToken, nil
	}
	return "", errors.New("the token service answered without a token")
}

// bearerParams reads the parameters of a challenge of the form
// Bearer realm="...",service="...",scope="...".
func bearerParams(challenge string) (map[string]string, bool) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(challenge), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return nil, false
	}
	params := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		key, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		var value string
		if strings.HasPrefix(after, `"`) {
			end := strings.Index(after[1:], `"`)
			if end < 0 {
				return nil, false
			}
			value, rest = after[1:1+end], after[2+end:]
		} else {
			value, rest, _ = strings.Cut(after, ",")
		}
		params[strings.ToLower(strings.TrimSpace(key))] = value
	}
	return params, true
}
