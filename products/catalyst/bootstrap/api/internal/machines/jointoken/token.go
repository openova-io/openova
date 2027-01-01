// Package jointoken makes every token a machine joins the region's cluster with
// that ends: the one token of the region's node pools with bounds (Pools) and
// the token of one enrolled machine (Workers). Both are bootstrap tokens of the
// cluster, which the cluster refuses after their end and removes by itself. The
// lasting token of the first nodes is not read here and given to no machine.
//
// A token stands in two places: its Secret bootstrap-token-<id> in kube-system,
// which the API server reads at a join, and the place its machine gets it from.
// No error, status, event or log line of this package holds a token; they name
// its id, which opens nothing.
package jointoken

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Namespace holds the node pools, the MachineWorkers and what this package publishes.
	Namespace = "catalyst-infra"
	// CAFile is the certificate bundle of the cluster, as every Pod gets it.
	CAFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	// ManagedBy is the label value of every object this package makes. The
	// admission policy of the chart lets its account write no other Secret.
	ManagedBy = "machine-controller-join-tokens"

	labelManagedBy = "app.kubernetes.io/managed-by"
	secretPrefix   = "bootstrap-token-"
	// nodeGroup is the group K3s gives a token of `k3s token create`: it lets
	// its bearer ask for the certificates of a node and nothing else.
	nodeGroup = "system:bootstrappers:k3s:default-node-token"

	idLength     = 6
	secretLength = 16
	alphabet     = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// Cluster makes and removes bootstrap tokens.
type Cluster struct {
	Client client.Client
	// CA gives the certificate bundle of the cluster; nil: no token is made.
	CA  func() ([]byte, error)
	Now func() time.Time
}

func (c Cluster) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

// token is one bootstrap token before it is stored.
type token struct {
	id, secret string
	end        time.Time
}

func newToken(end time.Time) (token, error) {
	id, err := random(idLength)
	if err != nil {
		return token{}, err
	}
	secret, err := random(secretLength)
	return token{id: id, secret: secret, end: end.UTC().Truncate(time.Second)}, err
}

// random gives n characters of the alphabet, each as likely as the other: a
// byte beyond the last whole multiple of the alphabet is drawn again.
func random(n int) (string, error) {
	out, b := make([]byte, 0, n), make([]byte, 1)
	for len(out) < n {
		if _, err := rand.Read(b); err != nil {
			return "", fmt.Errorf("draw a join token: %w", err)
		}
		if int(b[0]) < 256/len(alphabet)*len(alphabet) {
			out = append(out, alphabet[int(b[0])%len(alphabet)])
		}
	}
	return string(out), nil
}

// object is the Secret the API server knows the token by.
func (t token) object(description string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: secretPrefix + t.id,
			Labels: map[string]string{labelManagedBy: ManagedBy}},
		Type: corev1.SecretTypeBootstrapToken,
		Data: map[string][]byte{
			"token-id":                       []byte(t.id),
			"token-secret":                   []byte(t.secret),
			"description":                    []byte(description),
			"expiration":                     []byte(t.end.Format(time.RFC3339)),
			"usage-bootstrap-authentication": []byte("true"),
			"auth-extra-groups":              []byte(nodeGroup),
		},
	}
}

// full is the token in the form a K3s agent takes it: the hash of the cluster's
// certificate in front lets the agent refuse another cluster.
func (c Cluster) full(t token) (string, error) {
	if c.CA == nil {
		return "", errors.New("the certificate of the cluster is not known")
	}
	ca, err := c.CA()
	if err != nil {
		return "", fmt.Errorf("read the certificate of the cluster: %w", err)
	}
	digest, err := hashCA(ca)
	if err != nil {
		return "", fmt.Errorf("read the certificate of the cluster: %w", err)
	}
	return "K10" + digest + "::" + t.id + "." + t.secret, nil
}

// store gives the token to the cluster: from here on it lets a machine in.
func (c Cluster) store(ctx context.Context, t token, description string) error {
	if err := c.Client.Create(ctx, t.object(description)); err != nil {
		return fmt.Errorf("make the join token %s: %w", t.id, plain(err))
	}
	return nil
}

// alive reports whether the cluster still has the token. The account may not
// read the Secrets of kube-system, so it asks the API server to try a creation
// that is not carried out: a name that is taken is a token that is there.
func (c Cluster) alive(ctx context.Context, id string, end time.Time) (bool, error) {
	probe := token{id: id, end: end}.object("")
	delete(probe.Data, "token-secret")
	err := c.Client.Create(ctx, probe, client.DryRunAll)
	switch {
	case err == nil:
		return false, nil
	case apierrors.IsAlreadyExists(err):
		return true, nil
	}
	return false, fmt.Errorf("look for the join token %s: %w", id, plain(err))
}

// remove takes the token out of the cluster; one that is gone is no error.
func (c Cluster) remove(ctx context.Context, id string) error {
	err := c.Client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: secretPrefix + id}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove the join token %s: %w", id, plain(err))
	}
	return nil
}

// plainError keeps of an answer of the API server its reason alone. The message
// of an object that was refused can hold the object, and with it a token.
type plainError struct {
	reason string
	err    error
}

func (e plainError) Error() string { return e.reason }

// Is lets apierrors and errors.Is see the cause; it is never printed.
func (e plainError) Is(target error) bool { return errors.Is(e.err, target) }

func (e plainError) Status() metav1.Status {
	var s apierrors.APIStatus
	if errors.As(e.err, &s) {
		return metav1.Status{Status: metav1.StatusFailure, Code: s.Status().Code, Reason: s.Status().Reason, Message: e.reason}
	}
	return metav1.Status{Status: metav1.StatusFailure, Message: e.reason}
}

func plain(err error) error {
	var s apierrors.APIStatus
	switch {
	case err == nil:
		return nil
	case errors.As(err, &s):
		return plainError{fmt.Sprintf("the API server answered %d %s", s.Status().Code, apierrors.ReasonForError(err)), err}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return plainError{"the API server did not answer in time", err}
	}
	return plainError{"the API server was not reached", err}
}

// hashCA is the hash K3s puts in front of a token (clientaccess.hashCA): of one
// certificate the bytes of the file, of a bundle the root of its first one.
func hashCA(bundle []byte) (string, error) {
	var certs []*x509.Certificate
	for rest := bundle; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", err
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return "", errors.New("it holds no certificate")
	}
	hashed := bundle
	if len(certs) > 1 {
		roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
		for _, cert := range certs[1:] {
			if len(cert.AuthorityKeyId) == 0 || bytes.Equal(cert.AuthorityKeyId, cert.SubjectKeyId) {
				roots.AddCert(cert)
			} else {
				intermediates.AddCert(cert)
			}
		}
		if chains, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err == nil {
			hashed = chains[0][len(chains[0])-1].Raw
		}
	}
	digest := sha256.Sum256(hashed)
	return hex.EncodeToString(digest[:]), nil
}
