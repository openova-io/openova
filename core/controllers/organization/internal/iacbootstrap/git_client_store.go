// git_client_store.go: the id and the secret of a product's client at the Git
// server, in the secret store of the region the client belongs to (SVC-638).
//
// A value lies at mounted/data/<namespace>/sa/<account>/git-client-<declaration>/e1.
// The policy `workload` of bp-openbao lets exactly the ServiceAccount
// <namespace>/<account> read below that place. This writer may put a value and
// read whether one is there; it can read none back.
//
// OpenBao does not copy between regions, and each region's Git server issues
// its own secret. The writer therefore opens the peer region's store itself:
// its own store signs an identity token of audience openbao-peer-git-client,
// and the peer's store exchanges it for the role git-client, which writes
// these paths and nothing else (platform/openbao/chart, peer trust).
package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

const (
	// GitClientPeerRole is the role the writer takes at a peer's store.
	GitClientPeerRole = "git-client"
	// PeerCAFile is the certificate authority of every region's store
	// listener (ConfigMap openbao-listener-peer-ca of bp-openbao).
	PeerCAFile = "/etc/openbao-listener-peer-ca/ca.crt"
)

// GitClientRef names the place of one product's Git client.
type GitClientRef struct {
	Namespace   string
	Account     string // the ServiceAccount that reads the value
	Declaration string
}

func (r GitClientRef) path() (string, error) {
	if !validRobot(r.Namespace) || !validRobot(r.Account) || !validRobot(r.Declaration) {
		return "", fmt.Errorf("git client %s/%s/%s: a name is not [a-z0-9-]+", r.Namespace, r.Account, r.Declaration)
	}
	return r.Namespace + "/sa/" + r.Account + "/git-client-" + r.Declaration + "/e1", nil
}

// GitClientStore writes the values of Git clients into each region's store.
type GitClientStore struct {
	own  *OpenBaoStore
	self string
	peer *http.Client
}

// NewGitClientStore keeps the values of the region self in own's store and
// those of any other region in that region's store. peer is the HTTP client of
// the peers' listeners; nil trusts PeerCAFile only.
func NewGitClientStore(own *OpenBaoStore, self string, peer *http.Client) *GitClientStore {
	if peer == nil {
		peer = storetls.New(15*time.Second, PeerCAFile)
	}
	return &GitClientStore{own: own, self: self, peer: peer}
}

// Has reports whether region's store holds a value for ref.
func (s *GitClientStore) Has(ctx context.Context, region string, ref GitClientRef) (bool, error) {
	resp, err := s.call(ctx, region, http.MethodGet, "metadata", ref, nil)
	if err != nil {
		return false, fmt.Errorf("git-client-store.Has: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	has, err := holdsValue(resp)
	if err != nil {
		return false, fmt.Errorf("git-client-store.Has: %w", err)
	}
	return has, nil
}

// Put writes the client's id and secret into region's store.
func (s *GitClientStore) Put(ctx context.Context, region string, ref GitClientRef, clientID, clientSecret string) error {
	if clientID == "" || clientSecret == "" {
		return errors.New("git-client-store.Put: the client id or the secret is empty")
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{"client_id": clientID, "client_secret": clientSecret}})
	return s.write(ctx, "Put", region, http.MethodPost, "data", ref, body)
}

// Delete removes every version of the value of ref from region's store. An
// absent value is not an error.
func (s *GitClientStore) Delete(ctx context.Context, region string, ref GitClientRef) error {
	return s.write(ctx, "Delete", region, http.MethodDelete, "metadata", ref, nil)
}

func (s *GitClientStore) write(ctx context.Context, op, region, method, kind string, ref GitClientRef, body []byte) error {
	resp, err := s.call(ctx, region, method, kind, ref, body)
	if err != nil {
		return fmt.Errorf("git-client-store.%s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK, resp.StatusCode == http.StatusNoContent:
		return nil
	case method == http.MethodDelete && resp.StatusCode == http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("git-client-store.%s: %s", op, status(resp))
	}
}

func (s *GitClientStore) call(ctx context.Context, region, method, kind string, ref GitClientRef, body []byte) (*http.Response, error) {
	path, err := ref.path()
	if err != nil {
		return nil, err
	}
	hc, addr := s.own.cfg.HTTPClient, s.own.cfg.Addr
	token, err := s.own.login(ctx)
	if err != nil {
		return nil, err
	}
	if region != "" && region != s.self {
		if addr, err = peerStoreAddr(addr, region); err != nil {
			return nil, err
		}
		if token, err = s.peerLogin(ctx, region, addr, token); err != nil {
			return nil, fmt.Errorf("the store of region %s: %w", region, err)
		}
		hc = s.peer
	}
	return send(ctx, hc, addr, token, method, "mounted/"+kind+"/"+path, body)
}

// peerLogin exchanges this region's signed identity for a token of the role
// git-client at the peer's store.
func (s *GitClientStore) peerLogin(ctx context.Context, region, addr, ownToken string) (string, error) {
	if s.self == "" {
		return "", errors.New("this region has no id, so no peer can know its identity")
	}
	var identity struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := exchange(ctx, s.own.cfg.HTTPClient, s.own.cfg.Addr, ownToken, http.MethodGet, "identity/oidc/token/openbao-peer-"+GitClientPeerRole, nil, &identity); err != nil {
		return "", fmt.Errorf("sign the identity: %w", err)
	}
	if identity.Data.Token == "" {
		return "", errors.New("sign the identity: no token in the answer")
	}
	body, _ := json.Marshal(map[string]string{"role": GitClientPeerRole, "jwt": identity.Data.Token})
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := exchange(ctx, s.peer, addr, "", http.MethodPost, "auth/jwt-peer-"+s.self+"/login", body, &login); err != nil {
		return "", fmt.Errorf("log in: %w", err)
	}
	if login.Auth.ClientToken == "" {
		return "", errors.New("log in: no client token in the answer")
	}
	return login.Auth.ClientToken, nil
}

// exchange sends one request and decodes its 200 answer. The answer carries a
// token: an error names the status only when the store refused.
func exchange(ctx context.Context, hc *http.Client, addr, token, method, path string, body []byte, dst any) error {
	resp, err := send(ctx, hc, addr, token, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New(status(resp))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(dst); err != nil {
		return errors.New("the answer is not JSON")
	}
	return nil
}

// peerStoreAddr is the address of a peer region's store: the global Service
// openbao-<region>, at the listener stage of the own address.
func peerStoreAddr(own, region string) (string, error) {
	if !validRobot(region) {
		return "", fmt.Errorf("region %q is not [a-z0-9-]+", region)
	}
	u, err := url.Parse(own)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("the own store's address %q is no URL", own)
	}
	port := u.Port()
	if port == "" {
		port = "8202"
		if strings.EqualFold(u.Scheme, "http") {
			port = "8200"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort("openbao-"+region+".openbao.svc.cluster.local", port), nil
}
