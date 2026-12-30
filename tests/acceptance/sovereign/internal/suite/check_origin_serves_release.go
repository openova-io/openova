package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/imageorigin"
)

// Check SOV-G00, Origin serves the release (contract 4.4 of the Sovereign
// lifecycle design). The origin registry, the release path and the channel are
// ORIGIN_REGISTRY_SCHEME, ORIGIN_REGISTRY_HOST, REGISTRY_PATH_RELEASE and
// RELEASE_CHANNEL of ConfigMap flux-system/sovereign-variables of the primary
// region (the train provisions from the root origin). At that registry: the
// manifest of <path>/catalyst-bom:<channel> has one layer, release.yaml in the
// JSON form sovereign-ops release-build writes; the tag of its version has
// the same digest; every artifact and the kit answer HEAD of their manifest by
// digest: at the origin, at their path, when the platform publishes them there
// or when the origin is a registry of an installation, which holds the whole
// release; else at the registry they are published on, which
// REGISTRY_PROXY_PROJECTS_JSON or the artifact's source names. The parent
// registry is never asked for one: it would fetch the image (package
// imageorigin). A 401 Bearer challenge is answered with a token, asked
// with the host's login of the Docker client configuration when there is one.
// SOV-225 writes the check; FND-144, whose train publishes, makes it required.
const originReleaseID = "SOV-G00"

type originReleaseCheck struct {
	base func(host string) string // the address of a registry other than the origin; nil: https
}

func init() { RegisterCheck(originReleaseCheck{}) }

func (originReleaseCheck) ID() string { return originReleaseID }

// bom is the part of release.yaml the check reads.
type bom struct {
	Version   string
	Kit       struct{ Path, Digest string }
	Artifacts []bomArtifact
}

type bomArtifact struct{ Path, Digest, Source, Fetch string }

// askedAt returns the registry and the repository the presence of a is asked
// at, for an origin named host. projects is REGISTRY_PROXY_PROJECTS_JSON.
func (a bomArtifact) askedAt(projects map[string]string, host string) (string, string, error) {
	if projects[host] == "" && !imageorigin.IsParent(parentRegistry, host) {
		return host, a.Path, nil // a registry of an installation: it holds what the release lists
	}
	at, repo, err := imageorigin.Origin(parentRegistry, projects, host, a.Path)
	if a.Source != "" && (err != nil || at == host) {
		return a.Source, a.Path, nil
	}
	return at, repo, err
}

func (c originReleaseCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	var v map[string]string
	rec.Step(originReleaseID+".1", "the primary region's variables document names the origin registry, the release path and the channel", func(ev Evidence) error {
		if len(cc.Regions) == 0 {
			return errors.New("the run names no region")
		}
		cms, err := cc.Regions[0].GetList(ctx, "configmaps", "flux-system")
		if err != nil {
			return err
		}
		for _, cm := range cms {
			if meta, _ := cm["metadata"].(map[string]any); meta["name"] == "sovereign-variables" {
				data, _ := cm["data"].(map[string]any)
				v = map[string]string{}
				for _, k := range []string{"ORIGIN_REGISTRY_SCHEME", "ORIGIN_REGISTRY_HOST", "REGISTRY_PATH_RELEASE", "RELEASE_CHANNEL", "REGISTRY_PROXY_PROJECTS_JSON"} {
					v[k], _ = data[k].(string)
					ev[k] = v[k]
					if v[k] == "" {
						err = errors.Join(err, fmt.Errorf("%s is empty", k))
					}
				}
			}
		}
		if v == nil {
			return errors.New("flux-system/sovereign-variables is not in the primary region")
		}
		return err
	})
	o := origin{base: v["ORIGIN_REGISTRY_SCHEME"] + "://" + v["ORIGIN_REGISTRY_HOST"], host: v["ORIGIN_REGISTRY_HOST"], tokens: map[string]string{}}
	repo := v["REGISTRY_PATH_RELEASE"] + "/catalyst-bom"
	var rel bom
	var channelDigest string
	rec.Step(originReleaseID+".2", "the channel tag of catalyst-bom at the origin holds a release.yaml", func(ev Evidence) error {
		if o.host == "" || repo == "/catalyst-bom" || v["RELEASE_CHANNEL"] == "" {
			return errors.New("not measured: the variables document was not read")
		}
		ev["reference"] = o.host + "/" + repo + ":" + v["RELEASE_CHANNEL"]
		d, body, err := o.get(ctx, "/v2/"+repo+"/manifests/"+v["RELEASE_CHANNEL"], false)
		if err != nil {
			return err
		}
		var m struct{ Layers []struct{ Digest string } }
		if json.Unmarshal(body, &m) != nil || len(m.Layers) != 1 {
			return fmt.Errorf("the manifest %s is not a manifest with one layer", d)
		}
		_, blob, err := o.get(ctx, "/v2/"+repo+"/blobs/"+m.Layers[0].Digest, false)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(blob, &rel); err != nil || rel.Version == "" || rel.Kit.Digest == "" || len(rel.Artifacts) == 0 {
			return fmt.Errorf("release.yaml is not the JSON form with a version, a kit and artifacts (%v)", err)
		}
		channelDigest = d
		ev["digest"], ev["version"], ev["artifacts"] = d, rel.Version, len(rel.Artifacts)
		return nil
	})
	rec.Step(originReleaseID+".3", "the version tag of catalyst-bom resolves to the digest of the channel tag", func(ev Evidence) error {
		if channelDigest == "" {
			return errors.New("not measured: the release of the channel was not read")
		}
		d, _, err := o.get(ctx, "/v2/"+repo+"/manifests/"+rel.Version, true)
		ev["channel_digest"], ev["version_digest"] = channelDigest, d
		if err == nil && d != channelDigest {
			err = fmt.Errorf("%s:%s is %s and the channel %s is %s", repo, rel.Version, d, v["RELEASE_CHANNEL"], channelDigest)
		}
		return err
	})
	rec.Step(originReleaseID+".4", "every artifact of the release and its kit is present by digest at the registry it is published on", func(ev Evidence) error {
		if channelDigest == "" {
			return errors.New("not measured: the release of the channel was not read")
		}
		var projects map[string]string
		if err := json.Unmarshal([]byte(v["REGISTRY_PROXY_PROJECTS_JSON"]), &projects); err != nil {
			return fmt.Errorf("REGISTRY_PROXY_PROJECTS_JSON is not a JSON object of strings: %w", err)
		}
		ask := imageorigin.New(imageorigin.Transport{Parent: parentRegistry, Holds: o.host}, imageorigin.DockerLogins())
		ask.Base = func(host string) string {
			switch {
			case host == o.host:
				return o.base
			case c.base != nil:
				return c.base(host)
			}
			return "https://" + imageorigin.Endpoint(host)
		}
		var missing []string
		all := append(rel.Artifacts, bomArtifact{Path: rel.Kit.Path, Digest: rel.Kit.Digest})
		for _, a := range all {
			at, repo, err := a.askedAt(projects, o.host)
			if err == nil {
				_, err = ask.Digest(ctx, at, repo, a.Digest)
			}
			if err != nil {
				missing = append(missing, at+"/"+repo+"@"+a.Digest+": "+err.Error())
			}
		}
		ev["present"], ev["missing"] = len(all)-len(missing), missing
		if len(missing) > 0 {
			return fmt.Errorf("%d of %d are not served: %s", len(missing), len(all), strings.Join(missing, "; "))
		}
		return nil
	})
	return nil
}

// origin is the registry's distribution API.
type origin struct {
	base, host string
	tokens     map[string]string
}

var originChallenge = regexp.MustCompile(`([a-z]+)="([^"]*)"`)

// get asks for path (HEAD when head) and returns the digest the registry
// answers and the body. Any answer but 200 is an error.
func (o origin) get(ctx context.Context, path string, head bool) (string, []byte, error) {
	method := http.MethodGet
	if head {
		method = http.MethodHead
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, o.base+path, nil)
		if err != nil {
			return "", nil, err
		}
		req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "+
			"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
		if t := o.tokens[o.host]; t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			return "", nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && try == 0 {
			if err := o.login(ctx, resp.Header.Get("Www-Authenticate")); err != nil {
				return "", nil, err
			}
			continue
		}
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("%s%s answered %s", o.host, path, resp.Status)
		}
		return resp.Header.Get("Docker-Content-Digest"), body, err
	}
}

// login takes a token from the realm of a Bearer challenge.
func (o origin) login(ctx context.Context, challenge string) error {
	p := map[string]string{}
	for _, m := range originChallenge.FindAllStringSubmatch(challenge, -1) {
		p[m[1]] = m[2]
	}
	if !strings.HasPrefix(challenge, "Bearer ") || p["realm"] == "" {
		return fmt.Errorf("%s asks for a login that is not a Bearer challenge: %q", o.host, challenge)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p["realm"]+"?"+url.Values{"service": {p["service"]}, "scope": {p["scope"]}}.Encode(), nil)
	if err != nil {
		return err
	}
	if auth := imageorigin.DockerLogins()[o.host]; auth != "" {
		req.Header.Set("Authorization", "Basic "+auth)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&t) != nil || t.Token+t.AccessToken == "" {
		return fmt.Errorf("the token service of %s answered %s and no token", o.host, resp.Status)
	}
	if o.tokens[o.host] = t.Token; t.Token == "" {
		o.tokens[o.host] = t.AccessToken
	}
	return nil
}
