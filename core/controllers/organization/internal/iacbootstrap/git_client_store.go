// git_client_store.go: a person's client of a product at the Git server and the
// place of the person's grant, in the secret store of the region the client
// belongs to (SVC-638, ACC-640).
//
// Two values lie below mounted/data/<namespace>/sa/<account>/:
//
//	git-client-<declaration>/<person>   client_id, client_secret, region
//	git-grant-<declaration>/<person>    the grant, in the product's own form
//
// The policy `workload` of bp-openbao lets exactly the ServiceAccount
// <namespace>/<account> read both, and write a new version of the second. It may
// make no place itself: this writer makes the empty place of the grant together
// with the client and takes both away together, so there is a place for each
// member of the Organization and for nobody else. This writer may put a value
// and read whether one is there; it can read none back.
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

// GitClientRef names the places of one person's client of one product.
type GitClientRef struct {
	Namespace   string
	Account     string // the ServiceAccount that reads the value
	Declaration string
	Person      string // the id at the sign-in; "" is the shared client of SVC-638
}

// The two kinds of a place.
const (
	gitClientPlace = "git-client-"
	gitGrantPlace  = "git-grant-"
)

func (r GitClientRef) path(place string) (string, error) {
	person := r.Person
	if person == "" {
		person = "e1"
	}
	if !validRobot(r.Namespace) || !validRobot(r.Account) || !validRobot(r.Declaration) || !validRobot(person) {
		return "", fmt.Errorf("git client %s/%s/%s/%s: a name is not [a-z0-9-]+", r.Namespace, r.Account, r.Declaration, person)
	}
	return r.Namespace + "/sa/" + r.Account + "/" + place + r.Declaration + "/" + person, nil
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

// Has reports whether region's store holds the client of ref and the place of
// its grant.
func (s *GitClientStore) Has(ctx context.Context, region string, ref GitClientRef) (bool, error) {
	has, err := s.has(ctx, region, gitClientPlace, ref)
	if err != nil || !has {
		return false, err
	}
	return s.has(ctx, region, gitGrantPlace, ref)
}

func (s *GitClientStore) has(ctx context.Context, region, place string, ref GitClientRef) (bool, error) {
	resp, err := s.call(ctx, region, http.MethodGet, "metadata", place, ref, nil)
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

// Put writes the client's id and secret into region's store and makes the empty
// place of the grant when there is none. A grant that is there stays.
func (s *GitClientStore) Put(ctx context.Context, region string, ref GitClientRef, clientID, clientSecret string) error {
	if clientID == "" || clientSecret == "" {
		return errors.New("git-client-store.Put: the client id or the secret is empty")
	}
	if region == "" {
		region = s.stores.self
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{"client_id": clientID, "client_secret": clientSecret, "region": region}})
	if err := s.write(ctx, "Put", region, http.MethodPost, "data", gitClientPlace, ref, body); err != nil {
		return err
	}
	has, err := s.has(ctx, region, gitGrantPlace, ref)
	if err != nil || has {
		return err
	}
	// cas 0: only where there is no value.
	body, _ = json.Marshal(map[string]any{"data": map[string]string{}, "options": map[string]int{"cas": 0}})
	return s.write(ctx, "Put", region, http.MethodPost, "data", gitGrantPlace, ref, body)
}

// Withdraw removes the client of ref and leaves the grant.
func (s *GitClientStore) Withdraw(ctx context.Context, region string, ref GitClientRef) error {
	return s.write(ctx, "Withdraw", region, http.MethodDelete, "metadata", gitClientPlace, ref, nil)
}

// Delete removes the grant and the client of ref, every version of both, from
// region's store. An absent value is not an error. Without its place the product
// cannot write the grant again.
func (s *GitClientStore) Delete(ctx context.Context, region string, ref GitClientRef) error {
	for _, place := range []string{gitGrantPlace, gitClientPlace} {
		if err := s.write(ctx, "Delete", region, http.MethodDelete, "metadata", place, ref, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *GitClientStore) write(ctx context.Context, op, region, method, kind, place string, ref GitClientRef, body []byte) error {
	resp, err := s.call(ctx, region, method, kind, place, ref, body)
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

func (s *GitClientStore) call(ctx context.Context, region, method, kind, place string, ref GitClientRef, body []byte) (*http.Response, error) {
	path, err := ref.path(place)
	if err != nil {
		return nil, err
	}
	return s.stores.call(ctx, region, method, kind, path, body)
}
