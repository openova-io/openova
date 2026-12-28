package inventory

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
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// The ConfigMap of first-boot SSH trust. The virtual-machine module of each provider
// takes the variable ssh_ca_public_keys from it, through the varFiles of the
// Composition: a machine it creates accepts, for the user catalyst-ops, the
// certificates the SSH CA of OpenBao signs, and no password and no root login.
const (
	AccessNamespace = "catalyst-infra"
	AccessConfigMap = "machine-access"
	AccessKey       = "access.auto.tfvars.json"
	AccessVariable  = "ssh_ca_public_keys"
	// AccessInterval is how often the key of the CA is read again: a rotated CA reaches
	// the machines created after it within this time.
	AccessInterval = 10 * time.Minute
	// maxPublicKey bounds what is read of the answer of OpenBao.
	maxPublicKey = 16 << 10
)

// The ConfigMap the Jobs of the Plan node-ssh-trust of bp-system-upgrade-controller wait
// for. It holds the digest of the public keys machine-access carries. A container can only
// require a ConfigMap of its own namespace, so the kubelet holds the Jobs' container until
// the digest is here: it is written after the keys, never before. That chart renders the
// object, the publisher fills it.
const (
	TrustNamespace = "kube-system"
	TrustConfigMap = "node-ssh-trust-keys"
	TrustKey       = "sha256"
)

// AccessPublisher keeps the ConfigMap machine-access equal to the public key of the SSH
// CA of OpenBao. The key is public: OpenBao serves it at /v1/ssh/public_key without a
// token, and it is no credential. It runs on the leader only.
type AccessPublisher struct {
	Client   client.Client // writes the ConfigMap and the digest of the Plan node-ssh-trust
	Reader   client.Reader // reads both from the API server, not from a cache
	OpenBao  string        // the address of OpenBao (runner.CheckEndpoint)
	HTTP     *http.Client  // nil: openbao.NewHTTPClient of the listener CA named in openbao.CAFileEnv, ten seconds
	Interval time.Duration // zero: AccessInterval
}

// NeedLeaderElection keeps the publisher on the leader.
func (p *AccessPublisher) NeedLeaderElection() bool { return true }

// Start publishes at once and then at every interval until ctx ends. A failed round is
// logged and tried again at the next one.
func (p *AccessPublisher) Start(ctx context.Context) error {
	interval := p.Interval
	if interval <= 0 {
		interval = AccessInterval
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if err := p.Publish(ctx); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "publish the SSH CA key of OpenBao")
		}
		timer.Reset(interval)
	}
}

// NoAccessData is the content of the key access.auto.tfvars.json when there is no key of
// the CA: the variable ssh_ca_public_keys empty, so the varFile the Compositions name
// exists and a machine is created without first-boot trust.
const NoAccessData = `{"` + AccessVariable + `":[]}`

// Publish reads the key of the CA and writes the ConfigMap when its content differs.
// Without an address of OpenBao it writes NoAccessData. When the key cannot be read, a
// missing ConfigMap is created with NoAccessData and one that exists keeps its content,
// and the error is returned. Once the ConfigMap holds a key, its digest goes to the Plan
// node-ssh-trust, in every round, so that a digest that could not be written is written at
// the next one.
func (p *AccessPublisher) Publish(ctx context.Context) error {
	if p.OpenBao == "" {
		return p.write(ctx, NoAccessData, true)
	}
	key, err := p.caKey(ctx)
	data := ""
	if err == nil {
		data, err = AccessData(key)
	}
	if err != nil {
		if werr := p.write(ctx, NoAccessData, false); werr != nil {
			return errors.Join(err, werr)
		}
		return err
	}
	if err := p.write(ctx, data, true); err != nil {
		return err
	}
	return p.announce(ctx, data)
}

// announce sets the digest of data in the ConfigMap the Plan node-ssh-trust waits for, when
// it holds another one. An environment without that Plan has no such ConfigMap, and gets none.
func (p *AccessPublisher) announce(ctx context.Context, data string) error {
	cm := &corev1.ConfigMap{}
	err := p.Reader.Get(ctx, types.NamespacedName{Namespace: TrustNamespace, Name: TrustConfigMap}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the ConfigMap the Plan node-ssh-trust waits for: %w", err)
	}
	sum := sha256.Sum256([]byte(data))
	digest := hex.EncodeToString(sum[:])
	if cm.Data[TrustKey] == digest {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[TrustKey] = digest
	if err := p.Client.Update(ctx, cm); err != nil {
		return fmt.Errorf("write the digest of the SSH CA key for the Plan node-ssh-trust: %w", err)
	}
	return nil
}

// write creates the ConfigMap with data when it is missing; replace also sets data in
// one that exists and holds something else.
func (p *AccessPublisher) write(ctx context.Context, data string, replace bool) error {
	cm := &corev1.ConfigMap{}
	if err := p.Reader.Get(ctx, types.NamespacedName{Namespace: AccessNamespace, Name: AccessConfigMap}, cm); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: AccessNamespace, Name: AccessConfigMap,
				Labels: map[string]string{"app.kubernetes.io/managed-by": "machine-controller-inventory"}},
			Data: map[string]string{AccessKey: data},
		}
		return p.Client.Create(ctx, cm)
	}
	if !replace || cm.Data[AccessKey] == data {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[AccessKey] = data
	return p.Client.Update(ctx, cm)
}

func (p *AccessPublisher) caKey(ctx context.Context) ([]byte, error) {
	hc := p.HTTP
	if hc == nil {
		hc = openbao.NewHTTPClient(os.Getenv(openbao.CAFileEnv), 10*time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(p.OpenBao, "/")+"/v1/ssh/public_key", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read the SSH CA key of OpenBao: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPublicKey))
	if err != nil {
		return nil, fmt.Errorf("read the SSH CA key of OpenBao: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read the SSH CA key of OpenBao: status %d", resp.StatusCode)
	}
	return body, nil
}

// AccessData is the content of the key access.auto.tfvars.json: the variable
// ssh_ca_public_keys holding the one public key of the CA, in the form of
// authorized_keys. Anything else than exactly one SSH public key is an error, so a
// broken answer never reaches the machines.
func AccessData(key []byte) (string, error) {
	pub, _, _, rest, err := ssh.ParseAuthorizedKey(key)
	if err != nil {
		return "", fmt.Errorf("the SSH CA key of OpenBao is not an SSH public key: %w", err)
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return "", errors.New("OpenBao answered more than one SSH CA key")
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	b, err := json.Marshal(map[string][]string{AccessVariable: {line}})
	return string(b), err
}
