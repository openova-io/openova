package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// RegistrarStore keeps the sign-in of the client `application-registrar` of
// each Organization's realm (ADR-0069) in OpenBao, at a path only the
// sso-bridge reconciler reads. The controller writes it and can never read the
// value back: its producer role sees the metadata only.
//
// The regions of a Sovereign share one Keycloak and each has its own OpenBao,
// and in each a bridge registers the applications of that region. So the same
// sign-in lies in the store of every region (region_stores.go).
type RegistrarStore struct{ stores *regionStores }

// RegistrarPeerRole is the role the writer takes at a peer's store.
const RegistrarPeerRole = "realm-registrar"

// NewRegistrarStore keeps the sign-ins of the region self in own's store and
// those of any other region in that region's store. peer is the HTTP client of
// the peers' listeners; nil trusts PeerCAFile only.
func NewRegistrarStore(own *OpenBaoStore, self string, peer *http.Client) *RegistrarStore {
	return &RegistrarStore{stores: newRegionStores(own, self, RegistrarPeerRole, peer)}
}

// RegistrarPath is the path below mounted/data/ of one Organization's
// registrar. Its first segments are the namespace and the service account of
// the reader (platform/sso-bridge), as the policy `workload` of bp-openbao
// requires.
func RegistrarPath(slug string) string {
	return "sso-bridge/sa/sso-bridge-reconciler/realm-registrar-" + slug + "/e1"
}

func (s *RegistrarStore) call(ctx context.Context, region, slug, method, kind string, body []byte) (*http.Response, error) {
	if !validRobot(slug) {
		return nil, fmt.Errorf("organization name %q is not [a-z0-9-]+", slug)
	}
	return s.stores.call(ctx, region, method, kind, RegistrarPath(slug), body)
}

// Version is the number of the version stored in region, or "" when nothing is.
func (s *RegistrarStore) Version(ctx context.Context, region, slug string) (string, error) {
	resp, err := s.call(ctx, region, slug, http.MethodGet, "metadata", nil)
	if err != nil {
		return "", fmt.Errorf("registrar-store.Version: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		version, err := liveVersion(resp.Body)
		if err != nil {
			return "", fmt.Errorf("registrar-store.Version: decode: %w", err)
		}
		return version, nil
	case http.StatusNotFound:
		return "", nil
	default:
		return "", fmt.Errorf("registrar-store.Version: %s", status(resp))
	}
}

// Put stores the sign-in in region as a new version and returns its number.
func (s *RegistrarStore) Put(ctx context.Context, region, slug, clientID, secret string) (string, error) {
	if clientID == "" || secret == "" {
		return "", errors.New("registrar-store.Put: client id or secret is empty")
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{
		"client_id": clientID, "client_secret": secret, "realm": slug,
	}})
	resp, err := s.call(ctx, region, slug, http.MethodPost, "data", body)
	if err != nil {
		return "", fmt.Errorf("registrar-store.Put: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registrar-store.Put: %s", status(resp))
	}
	var out struct {
		Data struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil || out.Data.Version <= 0 {
		return "", errors.New("registrar-store.Put: the answer names no version")
	}
	return strconv.Itoa(out.Data.Version), nil
}

// Delete removes every version and the metadata of the Organization's path in
// region. An absent path is not an error; a refused sign-in is (ErrLoginRefused), so the
// caller keeps its finalizer until the secret is gone.
func (s *RegistrarStore) Delete(ctx context.Context, region, slug string) error {
	resp, err := s.call(ctx, region, slug, http.MethodDelete, "metadata", nil)
	if err != nil {
		return fmt.Errorf("registrar-store.Delete: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("registrar-store.Delete: %s", status(resp))
	}
}
