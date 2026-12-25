package firstboot

import (
	"bytes"
	"context"
	"crypto/tls"
	_ "embed" // the account manifest
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	localServer      = "https://127.0.0.1:6443"
	channelPath      = "/api/v1/sovereign/secondary-kubeconfig"
	postTryTimeout   = 15 * time.Second
	defaultRetries   = 12
	defaultRetryWait = 30 * time.Second
)

// accountManifest is the account ${NAME} (its ServiceAccount, its binding to
// cluster-admin and its token) whose token the post-back sends. It is the
// program's: user data carries no manifest.
//
//go:embed account.yaml
var accountManifest string

// channelBody is what the per-region channel of the catalyst-api reads.
type channelBody struct {
	DeploymentID   string `json:"deploymentId"`
	RegionKey      string `json:"regionKey"`
	KubeconfigYAML string `json:"kubeconfigYaml"`
	PeerKubeconfig string `json:"peerKubeconfig,omitempty"`
	NodeInternalIP string `json:"nodeInternalIp,omitempty"`
}

// postBack sends the node's kubeconfigs to the catalyst-api from the address
// and the bearer the values carry: a PUT to kubeconfig_put_url, and the
// per-region channel either always or only when the PUT gave up. It logs
// every answer and never fails the boot; the token is never logged.
func (b *boot) postBack(ctx context.Context, parent, peer []byte) {
	v := b.v
	role := pick(v.Str("sovereign_region_role") == "primary", "primary", "secondary")
	if ph := v.Str("kubeconfig_primary_host"); ph != "" && b.hostname != nil {
		host, _ := b.hostname()
		if (host == ph) != (role == "primary") {
			b.logf("%s kubeconfig PUT-back skipped: this node is %s, the region's primary node is %s", role, host, ph)
			return
		}
	}
	server := coalesce(v.Str("kubeconfig_server_ip"), b.nodeExternalIP)
	if server == "" {
		b.logf("%s kubeconfig PUT-back skipped: no address for the API server", role)
		return
	}
	to := []byte("https://" + server + ":6443")
	parent = bytes.ReplaceAll(parent, []byte(localServer), to)
	peer = bytes.ReplaceAll(peer, []byte(localServer), to)
	retries, wait := defaultRetries, defaultRetryWait
	if n, err := strconv.Atoi(v.Str("kubeconfig_retries")); err == nil && n >= 0 {
		retries = n
	}
	if n, err := strconv.Atoi(v.Str("kubeconfig_retry_seconds")); err == nil && n >= 0 {
		wait = time.Duration(n) * time.Second
	}
	c := postClient(v.Bool("kubeconfig_insecure_tls"))
	token := v.Str("kubeconfig_bearer_token")
	putFailed := false
	if put := v.Str("kubeconfig_put_url"); put != "" {
		code, err := b.send(ctx, c, retries+1, wait, http.MethodPut, put, "application/x-yaml", parent, token)
		b.logf("%s kubeconfig PUT-back -> HTTP %03d", role, code)
		if err != nil {
			b.logf("%s kubeconfig PUT-back: %v", role, err)
			putFailed = true
		}
	}
	channel, rk := v.Str("kubeconfig_channel"), v.Str("kubeconfig_region_key")
	if channel == "" || (channel == "fallback" && !putFailed) {
		return
	}
	if rk == "" {
		b.logf("%s kubeconfig PUT-back channel skipped: no region key", role)
		return
	}
	body := channelBody{DeploymentID: v.Str("deployment_id"), RegionKey: rk, KubeconfigYAML: string(parent)}
	if role != "primary" {
		body.PeerKubeconfig = string(peer)
	}
	if v.Bool("kubeconfig_channel_node_ip") {
		body.NodeInternalIP = b.nodeIP
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		b.logf("%s kubeconfig PUT-back channel: %v", role, err)
		return
	}
	url := strings.TrimRight(v.Str("catalyst_api_url"), "/") + channelPath
	if channel != "fallback" {
		code, err := b.send(ctx, c, retries+1, wait, http.MethodPost, url, "application/json", data.Bytes(), token)
		b.logf("%s kubeconfig PUT-back channel -> HTTP %03d", role, code)
		if err != nil {
			b.logf("%s kubeconfig PUT-back channel: %v", role, err)
		}
		return
	}
	up := strings.ToUpper(role)
	b.logf("%s-KUBECONFIG-CAPTURE-FAILED region=%s after %d retries; GET /api/v1/deployments/%s/kubeconfig stays 409 until this is repaired", up, rk, retries, v.Str("deployment_id"))
	code, err := b.send(ctx, c, 1, 0, http.MethodPost, url, "application/json", data.Bytes(), token)
	b.logf("%s-KUBECONFIG-FALLBACK per-region-channel regionKey=%s -> HTTP %03d", up, rk, code)
	if err != nil {
		b.logf("%s kubeconfig fallback: %v", role, err)
	}
	b.mark(ctx, "kubeconfig-put-FAILED")
}

// send makes the request up to tries times, waiting between two tries,
// until the answer is 2xx. It returns the last status (0 when none came).
func (b *boot) send(ctx context.Context, c *http.Client, tries int, wait time.Duration, method, url, ctype string, body []byte, token string) (int, error) {
	var code int
	var err error
	for i := 1; i <= tries; i++ {
		code, err = sendOnce(ctx, c, method, url, ctype, body, token)
		if err == nil {
			return code, nil
		}
		if i < tries {
			if serr := b.sleep(ctx, wait); serr != nil {
				return code, serr
			}
		}
	}
	return code, fmt.Errorf("no 2xx after %d tries: %w", tries, err)
}

func sendOnce(ctx context.Context, c *http.Client, method, url, ctype string, body []byte, token string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, postTryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ctype)
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// postClient is the client of the post-back; insecure skips the check of
// the server certificate, as the packs that ask for it did with curl -k.
func postClient(insecure bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} // #nosec G402 -- the values ask for it: the catalyst-api certificate is not trusted by a fresh node in that layout
	}
	return &http.Client{Transport: tr}
}
