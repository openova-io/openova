package releasesync

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// serviceAccount is where Kubernetes mounts the Pod's token and the cluster CA.
const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// nodeListLimit bounds the answer of the node list. A larger answer is an
// error, never cut short: a node left out would escape the version check.
const nodeListLimit = 16 << 20

// apiServer reads the region's nodes with the Pod's service account.
type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("release-sync runs in a Pod of the region's cluster: no Kubernetes service address or service account")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

// Nodes lists the region's nodes, kubelet versions and platforms. An answer that is not
// 2xx, and an empty list (a region always has a node), are errors.
func (a *apiServer) Nodes(ctx context.Context) ([]Node, error) {
	const path = "/api/v1/nodes"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, nodeListLimit+1))
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	if len(body) > nodeListLimit {
		return nil, fmt.Errorf("GET %s: the answer is larger than %d bytes, so it is not read", path, nodeListLimit)
	}
	if err := status("GET "+path, resp.StatusCode, body); err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				NodeInfo struct {
					KubeletVersion  string `json:"kubeletVersion"`
					OperatingSystem string `json:"operatingSystem"`
					Architecture    string `json:"architecture"`
				} `json:"nodeInfo"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("GET %s: the API server lists no node", path)
	}
	nodes := make([]Node, 0, len(list.Items))
	for _, it := range list.Items {
		n, i := Node{Name: it.Metadata.Name, Kubelet: it.Status.NodeInfo.KubeletVersion}, it.Status.NodeInfo
		if i.OperatingSystem != "" && i.Architecture != "" {
			n.Platform = i.OperatingSystem + "/" + i.Architecture
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// status turns an answer that is not 2xx into an error: 429 and 5xx may be
// retried, every other code is a failure that names the API server's message.
func status(call string, code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	var st struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &st)
	err := fmt.Errorf("%s: HTTP %d %s", call, code, st.Message)
	if code == http.StatusTooManyRequests || code >= 500 {
		return ops.Transient(err)
	}
	return err
}
