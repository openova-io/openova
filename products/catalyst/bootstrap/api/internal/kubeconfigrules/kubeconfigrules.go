// Package kubeconfigrules is the one place that decides whether a kubeconfig
// document may be stored or turned into a client by this API.
//
// A kubeconfig the API holds came from a cluster, over the network. It is data:
// it carries its certificates and its token inline. A document that instead
// names a program to run or a file to read would make THIS process run or read
// it, so such a document is refused, whatever else it holds.
//
// Two callers, one rule:
//
//   - an entrance, which is about to store a document, calls Check;
//   - a loader, which is about to build a client from a stored document, calls
//     RESTConfig (or Load, when it needs the parsed document only).
//
// No other file of this module parses a kubeconfig with clientcmd
// (kubeconfigrules_guard_test.go holds that).
package kubeconfigrules

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules/internal/owntoken"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ErrRefused is wrapped by every refusal of this package.
var ErrRefused = errors.New("kubeconfig refused")

// Check refuses a document that an entrance must not store: one that does not
// parse, and one with an entry that names a program or a file. The error names
// the kind of entry and the field, never a value of the document.
func Check(raw []byte) error {
	cfg, err := parse(raw)
	if err != nil {
		return err
	}
	return refuse(cfg, false)
}

// Load parses a stored document under the rule of a loader.
func Load(raw []byte) (*clientcmdapi.Config, error) {
	cfg, err := parse(raw)
	if err != nil {
		return nil, err
	}
	if err := refuse(cfg, ownClusterDocument(cfg)); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RESTConfig builds the client configuration of a stored document under the
// rule of a loader.
func RESTConfig(raw []byte) (*rest.Config, error) {
	if _, err := Load(raw); err != nil {
		return nil, err
	}
	return clientcmd.RESTConfigFromKubeConfig(raw)
}

func parse(raw []byte) (*clientcmdapi.Config, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("%w: the document is empty", ErrRefused)
	}
	cfg, err := clientcmd.Load(raw)
	if err != nil {
		// The parser's own words can quote the document, so they stay out.
		return nil, fmt.Errorf("%w: the document does not parse as a kubeconfig", ErrRefused)
	}
	return cfg, nil
}

// refuse reads EVERY entry, not only the current context: a document is stored
// whole, and which context a later reader selects is not known here.
func refuse(cfg *clientcmdapi.Config, ownCluster bool) error {
	var found []string
	for _, user := range cfg.AuthInfos {
		if user == nil {
			continue
		}
		if user.Exec != nil {
			found = append(found, "user.exec")
		}
		if user.AuthProvider != nil {
			found = append(found, "user.auth-provider")
		}
		if user.TokenFile != "" && (!ownCluster || user.TokenFile != owntoken.File) {
			found = append(found, "user.tokenFile")
		}
		if user.ClientCertificate != "" {
			found = append(found, "user.client-certificate")
		}
		if user.ClientKey != "" {
			found = append(found, "user.client-key")
		}
	}
	for _, cluster := range cfg.Clusters {
		if cluster != nil && cluster.CertificateAuthority != "" {
			found = append(found, "cluster.certificate-authority")
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.Strings(found)
	return fmt.Errorf("%w: it names a program or a file (%s); only inline data is accepted",
		ErrRefused, strings.Join(found, ", "))
}

// ownClusterDocument is the one named exception, for loaders only. The API
// writes a document for the cluster it runs in itself, and that document names
// this Pod's projected token file, because the kubelet rotates the token in
// place. The exception holds only when every cluster entry of the document is
// this Pod's own API server, so the token can go nowhere else.
func ownClusterDocument(cfg *clientcmdapi.Config) bool {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" || len(cfg.Clusters) == 0 {
		return false
	}
	own := "https://" + net.JoinHostPort(host, port)
	for _, cluster := range cfg.Clusters {
		if cluster == nil || cluster.Server != own || cluster.ProxyURL != "" {
			return false
		}
	}
	return true
}
