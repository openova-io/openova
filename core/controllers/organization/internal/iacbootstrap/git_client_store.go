// git_client_store.go: the id and the secret of a product's client at the Git
// server, in the secret store of the region the client belongs to (SVC-638).
//
// A value lies at mounted/data/<namespace>/sa/<account>/git-client-<declaration>/e1.
// The policy `workload` of bp-openbao lets exactly the ServiceAccount
// <namespace>/<account> read below that place. This writer may put a value and
// read whether one is there; it can read none back.
//
// Each region's Git server issues its own secret, so the writer opens the peer
// region's store itself (region_stores.go), as the role git-client, which
// writes these paths and nothing else.
package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	stores *regionStores
}

// NewGitClientStore keeps the values of the region self in own's store and
// those of any other region in that region's store. peer is the HTTP client of
// the peers' listeners; nil trusts PeerCAFile only.
func NewGitClientStore(own *OpenBaoStore, self string, peer *http.Client) *GitClientStore {
	return &GitClientStore{stores: newRegionStores(own, self, GitClientPeerRole, peer)}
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
	return s.stores.call(ctx, region, method, kind, path, body)
}
