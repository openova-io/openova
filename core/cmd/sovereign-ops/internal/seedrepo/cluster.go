package seedrepo

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"sigs.k8s.io/yaml"
)

// serviceAccount is where Kubernetes mounts the Pod's token and the
// cluster's certificate authority.
const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// Main parses the flags of seed-repo and runs SeedRegions against the cluster
// the Pod runs in, the follower regions read through --peer-kubeconfigs, and
// the Gitea server at --git-url. The Gitea token is the file --git-token-file
// or the key token of the Secret --git-token-secret, read with the Pod's
// service account.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("seed-repo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	region := fs.String("region", "", "region ID, the name of the writer region's folder (required)")
	followers := fs.String("followers", "", "comma-separated IDs of the follower regions the writer seeds too")
	peerDir := fs.String("peer-kubeconfigs", "", "folder of <region key>.yaml kubeconfigs of the follower regions")
	repo := fs.String("repo", "openova/sovereign-regions", "the Sovereign's repository, <owner>/<name>")
	gitURL := fs.String("git-url", "", "base URL of the Gitea server (required)")
	tokenFile := fs.String("git-token-file", "", "file that holds the Gitea access token")
	tokenSecret := fs.String("git-token-secret", "", "<namespace>/<name> of the Secret whose key token is the Gitea access token")
	err := fs.Parse(args)
	owner, name, _ := strings.Cut(*repo, "/")
	if err != nil || *region == "" || *gitURL == "" || (*tokenFile == "") == (*tokenSecret == "") || fs.NArg() != 0 ||
		owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, errors.New("usage: seed-repo --region <id> --git-url <url> (--git-token-file <file> | --git-token-secret <namespace>/<name>) " +
			"[--followers <id>,...] [--peer-kubeconfigs <folder>] [--repo <owner>/<name>]")
	}
	c, err := inCluster()
	if err != nil {
		return nil, err
	}
	token, err := gitToken(ctx, c, *tokenFile, *tokenSecret)
	if err != nil {
		return nil, err
	}
	peers, err := LoadPeers(*peerDir)
	if err != nil {
		return nil, err
	}
	newWriter := func(fqdn string) (gitwrite.Writer, error) {
		return gitwrite.New(gitwrite.Config{BaseURL: *gitURL, Tokens: gitwrite.SharedTokenSource(token), RobotDomain: "robots." + fqdn})
	}
	return SeedRegions(ctx, c, peers, newWriter, *region, splitList(*followers), gitwrite.Repo{Owner: owner, Name: name})
}

// gitToken returns the Gitea token from the file, or from the key token of
// the Secret <namespace>/<name> of the cluster.
func gitToken(ctx context.Context, c Cluster, file, secret string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(b)) == "" {
			return "", fmt.Errorf("the token file %s is empty", file)
		}
		return strings.TrimSpace(string(b)), nil
	}
	ns, name, ok := strings.Cut(secret, "/")
	if !ok || ns == "" || name == "" {
		return "", fmt.Errorf("--git-token-secret %q is not <namespace>/<name>", secret)
	}
	obj, err := c.Get(ctx, "v1", "Secret", ns, name)
	if err != nil {
		return "", fmt.Errorf("read Secret %s: %w", secret, err)
	}
	data, _ := obj["data"].(map[string]interface{})
	enc, _ := data["token"].(string)
	b, err := base64.StdEncoding.DecodeString(enc)
	if obj == nil || err != nil || strings.TrimSpace(string(b)) == "" {
		// Not there yet (it is minted by bp-catalyst-platform): a retry may find it.
		return "", ops.Transient(fmt.Errorf("the Secret %s has no key token", secret))
	}
	return strings.TrimSpace(string(b)), nil
}

// apiServer reads objects from the Kubernetes API. token is empty when the
// client authenticates with a certificate.
type apiServer struct {
	base, token string
	client      *http.Client
}

func newAPIServer(base, token string, cfg *tls.Config) *apiServer {
	cfg.MinVersion = tls.VersionTLS12
	return &apiServer{base: strings.TrimSuffix(base, "/"), token: token,
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 30 * time.Second}}
}

// inCluster reads with the Pod's service account.
func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("seed-repo runs in a Pod of the region's cluster: no Kubernetes service address or service account")
	}
	return newAPIServer("https://"+net.JoinHostPort(host, port), strings.TrimSpace(string(token)), &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}), nil
}

// kubeconfig holds the fields of a kubeconfig file that seed-repo uses.
type kubeconfig struct {
	CurrentContext string `json:"current-context"`
	Contexts       []struct {
		Name    string `json:"name"`
		Context struct {
			Cluster string `json:"cluster"`
			User    string `json:"user"`
		} `json:"context"`
	} `json:"contexts"`
	Clusters []struct {
		Name    string `json:"name"`
		Cluster struct {
			Server string `json:"server"`
			CAData string `json:"certificate-authority-data"`
		} `json:"cluster"`
	} `json:"clusters"`
	Users []struct {
		Name string `json:"name"`
		User struct {
			Token    string `json:"token"`
			CertData string `json:"client-certificate-data"`
			KeyData  string `json:"client-key-data"`
		} `json:"user"`
	} `json:"users"`
}

// fromKubeconfig reads with the current context of a kubeconfig file (the
// only context when none is current): a bearer token or a client
// certificate, and the cluster's certificate authority.
func fromKubeconfig(path string) (*apiServer, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var kc kubeconfig
	if err := yaml.Unmarshal(b, &kc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	ctxName := kc.CurrentContext
	if ctxName == "" && len(kc.Contexts) == 1 {
		ctxName = kc.Contexts[0].Name
	}
	var clusterName, userName string
	for _, c := range kc.Contexts {
		if c.Name == ctxName {
			clusterName, userName = c.Context.Cluster, c.Context.User
		}
	}
	cfg, base := &tls.Config{MinVersion: tls.VersionTLS12}, ""
	for _, c := range kc.Clusters {
		if c.Name == clusterName {
			base = c.Cluster.Server
			ca, err := base64.StdEncoding.DecodeString(c.Cluster.CAData)
			pool := x509.NewCertPool()
			if err != nil || !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("%s: the cluster %s has no certificate-authority-data", path, clusterName)
			}
			cfg.RootCAs = pool
		}
	}
	if !strings.HasPrefix(base, "https://") {
		return nil, fmt.Errorf("%s: the context %q names no cluster with an https server", path, ctxName)
	}
	for _, u := range kc.Users {
		if u.Name != userName {
			continue
		}
		if u.User.Token != "" {
			return newAPIServer(base, u.User.Token, cfg), nil
		}
		cert, cerr := base64.StdEncoding.DecodeString(u.User.CertData)
		key, kerr := base64.StdEncoding.DecodeString(u.User.KeyData)
		pair, err := tls.X509KeyPair(cert, key)
		if cerr != nil || kerr != nil || err != nil {
			return nil, fmt.Errorf("%s: the user %s has no token and no usable client certificate", path, userName)
		}
		cfg.Certificates = []tls.Certificate{pair}
		return newAPIServer(base, "", cfg), nil
	}
	return nil, fmt.Errorf("%s: the context %q names no user", path, ctxName)
}

// plurals maps the kinds seed-repo reads to their resource names.
var plurals = map[string]string{"ConfigMap": "configmaps", "Secret": "secrets", "Kustomization": "kustomizations", "OCIRepository": "ocirepositories"}

func (a *apiServer) Get(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]interface{}, error) {
	prefix := "/apis/"
	if apiVersion == "v1" {
		prefix = "/api/"
	}
	path := prefix + apiVersion + "/namespaces/" + namespace + "/" + plurals[kind] + "/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, ops.Transient(fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode))
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	// UseNumber keeps every number as the API server wrote it.
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	var obj map[string]interface{}
	if err := dec.Decode(&obj); err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	return obj, nil
}
