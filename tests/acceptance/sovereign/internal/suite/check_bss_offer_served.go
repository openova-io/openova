package suite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G03, Committed offer is served (BSS-102; docs/adr/
// 0028-commerce-and-billing.md, decision B5). Three steps, each on the
// writer region (the first region of the run):
//
//  1. The fleet repository holds the carrier file clusters/<fqdn>/intent/
//     commerce/commerce-offer.yaml: catalyst-api reads it from Gitea with its
//     own address and token (kubectl exec into deploy/catalyst-api), and it is
//     the ConfigMap commerce-offer with an annotation
//     commerce.openova.io/offer-hash.
//  2. Flux applied it: the ConfigMap catalyst-system/commerce-offer carries
//     the labels app.kubernetes.io/managed-by: flux and
//     kustomize.toolkit.fluxcd.io/name: sovereign-intent (the label
//     kustomize-controller puts on what it applies), its offer-hash is the
//     file's, and its offer.json hashes to it.
//  3. catalyst-api serves it: GET <console>/api/v1/commerce/offer with no
//     session, offerServedSamples times over new connections (the console's
//     host is served by every region behind one address), answers 200 each
//     time with ETag "<offer-hash>", the ConfigMap's
//     commerce.openova.io/offer-version in X-Offer-Version and a body that
//     hashes to the offer-hash; and a request with that ETag in If-None-Match
//     answers 304.
//
// The hash is the content hash of the offer contract
// (docs/contracts/commerce-offer.schema.json, field content_hash), computed
// here. The check changes nothing. The name of the Sovereign is the value
// sovereignFQDN that step D0.1 of the discovery recorded.
const offerServedID = "BSS-G03"

const (
	offerServedTimeout = 30 * time.Second
	offerServedSamples = 12
	offerServedNS      = "catalyst-system"
	offerServedName    = "commerce-offer"
	offerServedKS      = "sovereign-intent" // clusters/_template/sovereign-region/base/intent-kustomization.yaml
)

// offerServedRead runs in catalyst-api with its Git host and token and prints
// the file $1 of branch main of the fleet repository, a line break, and the
// HTTP status.
const offerServedRead = `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/raw/$1?ref=main"`

var (
	offerServedHashLine = regexp.MustCompile(`(?m)^\s+commerce\.openova\.io/offer-hash:\s*"?(sha256:[0-9a-f]{64})"?\s*$`)
	offerServedKind     = regexp.MustCompile(`(?m)^kind:\s*ConfigMap\s*$`)
	offerServedNameLine = regexp.MustCompile(`(?m)^\s+name:\s*commerce-offer\s*$`)
)

type offerServedCheck struct {
	kubectl   kubectlFunc
	transport http.RoundTripper // nil: a new connection per request
}

func init() { RegisterCheck(offerServedCheck{kubectl: kube.Region.Run}) }

func (offerServedCheck) ID() string { return offerServedID }

// offerServedCM is what step 2 read of the ConfigMap.
type offerServedCM struct {
	hash, version string
}

func (c offerServedCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := sovereignFQDN(cc.Prior)
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	base := "https://console." + fqdn
	if cc.API != nil && cc.API.Base != "" {
		base = cc.API.Base
	}
	transport := c.transport
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DisableKeepAlives = true
		transport = t
	}
	client := &http.Client{Transport: transport, Timeout: offerServedTimeout}
	path := "clusters/" + fqdn + "/intent/commerce/" + offerServedName + ".yaml"

	var fileHash string
	var cm offerServedCM
	ok := checkStep(rec, offerServedID, 1, "the fleet repository holds "+path, func(ev Evidence) error {
		var err error
		fileHash, err = c.file(ctx, region, path, ev)
		return err
	})
	ok = ok && checkStep(rec, offerServedID, 2, "Flux applied the committed offer as ConfigMap "+offerServedNS+"/"+offerServedName+" in region "+region.ID, func(ev Evidence) error {
		var err error
		cm, err = c.configMap(ctx, region, fileHash, ev)
		return err
	})
	if ok {
		checkStep(rec, offerServedID, 3, "GET /api/v1/commerce/offer serves the committed offer with its hash as ETag, and 304 to that ETag", func(ev Evidence) error {
			return offerServedRoute(ctx, client, base, cm, ev)
		})
	}
	return nil
}

// file reads the carrier file through catalyst-api and returns its
// offer-hash annotation.
func (c offerServedCheck) file(ctx context.Context, region kube.Region, path string, ev Evidence) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", offerServedNS, "exec", "deploy/catalyst-api", "--", "sh", "-c", offerServedRead, "sh", path)
	if err != nil {
		return "", fmt.Errorf("read %s through catalyst-api: %w", path, err)
	}
	text := strings.TrimRight(string(out), "\n")
	cut := strings.LastIndex(text, "\n")
	if cut < 0 {
		return "", fmt.Errorf("reading %s printed no file and status: %q", path, text)
	}
	status, _ := strconv.Atoi(strings.TrimSpace(text[cut+1:]))
	ev["file_status"] = status
	if status != http.StatusOK {
		return "", fmt.Errorf("the fleet repository answers HTTP %d for %s; want 200: the offer is not committed", status, path)
	}
	body := text[:cut]
	m := offerServedHashLine.FindStringSubmatch(body)
	if !offerServedKind.MatchString(body) || !offerServedNameLine.MatchString(body) || m == nil {
		return "", fmt.Errorf("%s is not the ConfigMap %s with an annotation commerce.openova.io/offer-hash", path, offerServedName)
	}
	ev["file_hash"] = m[1]
	return m[1], nil
}

// configMap reads the applied ConfigMap and judges it against the file's
// hash.
func (c offerServedCheck) configMap(ctx context.Context, region kube.Region, fileHash string, ev Evidence) (offerServedCM, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", offerServedNS, "get", "configmap", offerServedName, "-o", "json")
	if err != nil {
		return offerServedCM{}, fmt.Errorf("read ConfigMap %s/%s: %w", offerServedNS, offerServedName, err)
	}
	var obj struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		return offerServedCM{}, fmt.Errorf("ConfigMap %s/%s: %w", offerServedNS, offerServedName, err)
	}
	labels, ann := obj.Metadata.Labels, obj.Metadata.Annotations
	cm := offerServedCM{hash: ann["commerce.openova.io/offer-hash"], version: ann["commerce.openova.io/offer-version"]}
	ev["managed_by"], ev["kustomization"] = labels["app.kubernetes.io/managed-by"], labels["kustomize.toolkit.fluxcd.io/name"]
	ev["cm_hash"], ev["cm_version"] = cm.hash, cm.version
	if labels["app.kubernetes.io/managed-by"] != "flux" || labels["kustomize.toolkit.fluxcd.io/name"] != offerServedKS {
		return cm, fmt.Errorf("ConfigMap %s/%s has labels managed-by %q and kustomize.toolkit.fluxcd.io/name %q; want flux and %s: Flux did not apply it", offerServedNS, offerServedName, ev["managed_by"], ev["kustomization"], offerServedKS)
	}
	if _, err := strconv.ParseInt(cm.version, 10, 64); err != nil {
		return cm, fmt.Errorf("ConfigMap %s/%s: annotation commerce.openova.io/offer-version %q is not an integer", offerServedNS, offerServedName, cm.version)
	}
	body, ok := obj.Data["offer.json"]
	if !ok {
		return cm, fmt.Errorf("ConfigMap %s/%s has no key offer.json", offerServedNS, offerServedName)
	}
	h, err := offerServedHash([]byte(body))
	if err != nil {
		return cm, fmt.Errorf("ConfigMap %s/%s: offer.json: %w", offerServedNS, offerServedName, err)
	}
	ev["cm_body_hash"] = h
	if h != cm.hash {
		return cm, fmt.Errorf("ConfigMap %s/%s: offer.json hashes to %s and the annotation says %s", offerServedNS, offerServedName, h, cm.hash)
	}
	if cm.hash != fileHash {
		return cm, fmt.Errorf("the cluster holds the offer %s and the fleet repository %s: Flux has not applied the committed offer", cm.hash, fileHash)
	}
	return cm, nil
}

// offerServedRoute asks the route offerServedSamples times and then once
// with If-None-Match.
func offerServedRoute(ctx context.Context, client *http.Client, base string, cm offerServedCM, ev Evidence) error {
	url := base + "/api/v1/commerce/offer"
	etag := `"` + cm.hash + `"`
	bad := map[string]int{}
	statuses := make([]int, 0, offerServedSamples)
	for i := 0; i < offerServedSamples; i++ {
		status, body, hdr, err := offerServedGet(ctx, client, url, "")
		statuses = append(statuses, status)
		if err != nil {
			if _, seen := ev["route_error"]; !seen {
				ev["route_error"] = err.Error()
			}
			bad["a failed request"]++
			continue
		}
		if status != http.StatusOK {
			bad[fmt.Sprintf("HTTP %d", status)]++
			continue
		}
		if got := hdr.Get("ETag"); got != etag {
			bad["ETag "+got]++
			continue
		}
		if got := hdr.Get("X-Offer-Version"); got != cm.version {
			bad["X-Offer-Version "+strconv.Quote(got)]++
			continue
		}
		if h, err := offerServedHash(body); err != nil || h != cm.hash {
			bad["a body that does not hash to the ETag"]++
		}
	}
	ev["route_statuses"] = statuses
	if len(bad) > 0 {
		parts := []string{}
		for _, k := range sortedKeys(bad) {
			parts = append(parts, fmt.Sprintf("%d %s", bad[k], k))
		}
		return fmt.Errorf("GET %s over %d new connections, want 200 with ETag %s, X-Offer-Version %s and the committed body each time: %s", url, offerServedSamples, etag, cm.version, strings.Join(parts, ", "))
	}
	status, _, _, err := offerServedGet(ctx, client, url, etag)
	ev["conditional_status"] = status
	if err != nil {
		return err
	}
	if status != http.StatusNotModified {
		return fmt.Errorf("GET %s with If-None-Match %s answers HTTP %d; want 304", url, etag, status)
	}
	return nil
}

// offerServedGet makes one request with no session and reads the answer.
func offerServedGet(ctx context.Context, client *http.Client, url, ifNoneMatch string) (int, []byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("GET %s: read body: %w", url, err)
	}
	return res.StatusCode, b, res.Header, nil
}

// offerServedHash is the content hash of an offer document as the contract
// defines it: "sha256:" and the hex SHA-256 of the canonical JSON of the
// document without its top-level fields version, content_hash and
// published_at (object keys sorted, no white space, numbers as written,
// HTML characters not escaped).
func offerServedHash(body []byte) (string, error) {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return "", err
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("data after the document")
	}
	delete(doc, "version")
	delete(doc, "content_hash")
	delete(doc, "published_at")
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
