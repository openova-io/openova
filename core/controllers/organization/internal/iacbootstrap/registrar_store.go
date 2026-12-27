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
// each Organization's realm (ADR-0050) in OpenBao, at a path only the
// sso-bridge reconciler reads. The controller writes it and can never read the
// value back: its producer role sees the metadata only.
type RegistrarStore struct{ bao *OpenBaoStore }

// NewRegistrarStore builds the store; it signs in like NewOpenBaoStore.
func NewRegistrarStore(cfg OpenBaoConfig) *RegistrarStore {
	return &RegistrarStore{bao: NewOpenBaoStore(cfg)}
}

// RegistrarPath is the path below mounted/data/ of one Organization's
// registrar. Its first segments are the namespace and the service account of
// the reader (platform/sso-bridge), as the policy `workload` of bp-openbao
// requires.
func RegistrarPath(slug string) string {
	return "sso-bridge/sa/sso-bridge-reconciler/realm-registrar-" + slug + "/e1"
}

func (s *RegistrarStore) call(ctx context.Context, slug, method, kind string, body []byte) (*http.Response, error) {
	if !validRobot(slug) {
		return nil, fmt.Errorf("organization name %q is not [a-z0-9-]+", slug)
	}
	return s.bao.callPath(ctx, RegistrarPath(slug), method, kind, body)
}

// Version is the number of the stored version, or "" when nothing is stored.
func (s *RegistrarStore) Version(ctx context.Context, slug string) (string, error) {
	resp, err := s.call(ctx, slug, http.MethodGet, "metadata", nil)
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

// Put stores the sign-in as a new version and returns that version's number.
func (s *RegistrarStore) Put(ctx context.Context, slug, clientID, secret string) (string, error) {
	if clientID == "" || secret == "" {
		return "", errors.New("registrar-store.Put: client id or secret is empty")
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{
		"client_id": clientID, "client_secret": secret, "realm": slug,
	}})
	resp, err := s.call(ctx, slug, http.MethodPost, "data", body)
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

// Delete removes every version and the metadata of the Organization's path. An
// absent path is not an error; a refused sign-in is (ErrLoginRefused), so the
// caller keeps its finalizer until the secret is gone.
func (s *RegistrarStore) Delete(ctx context.Context, slug string) error {
	resp, err := s.call(ctx, slug, http.MethodDelete, "metadata", nil)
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
