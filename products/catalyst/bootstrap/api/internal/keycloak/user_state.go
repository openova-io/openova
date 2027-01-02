package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// UserState is whether a user may sign in.
type UserState int

const (
	// UserUnknown comes only together with an error.
	UserUnknown UserState = iota
	UserEnabled
	UserDisabled
	UserMissing
)

// UserState reads the state of the user with this id.
func (c *Client) UserState(ctx context.Context, userID string) (UserState, error) {
	saToken, err := c.serviceAccountToken(ctx)
	if err != nil {
		return UserUnknown, fmt.Errorf("keycloak.UserState: service account token: %w", err)
	}
	return c.userState(ctx, saToken, userID)
}

// UserIDByEmail reads the id of the user with this address, "" when there is
// none.
func (c *Client) UserIDByEmail(ctx context.Context, email string) (string, error) {
	saToken, err := c.serviceAccountToken(ctx)
	if err != nil {
		return "", fmt.Errorf("keycloak.UserIDByEmail: service account token: %w", err)
	}
	userID, _, err := c.findUserByEmail(ctx, saToken, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return "", fmt.Errorf("keycloak.UserIDByEmail: %w", err)
	}
	return userID, nil
}

// UserEmail reads the address of the user with this id, "" when there is no
// such user or it has no address.
func (c *Client) UserEmail(ctx context.Context, userID string) (string, error) {
	saToken, err := c.serviceAccountToken(ctx)
	if err != nil {
		return "", fmt.Errorf("keycloak.UserEmail: service account token: %w", err)
	}
	body, err := c.getUser(ctx, saToken, userID)
	if err != nil || body == nil {
		return "", err
	}
	var user struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", fmt.Errorf("keycloak: decode user: %w", err)
	}
	if user.ID == "" {
		return "", errors.New("keycloak: GET user: the answer names no user")
	}
	return user.Email, nil
}

// UserStateByEmail reads the state of the user with this address.
func (c *Client) UserStateByEmail(ctx context.Context, email string) (UserState, error) {
	saToken, err := c.serviceAccountToken(ctx)
	if err != nil {
		return UserUnknown, fmt.Errorf("keycloak.UserStateByEmail: service account token: %w", err)
	}
	userID, _, err := c.findUserByEmail(ctx, saToken, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return UserUnknown, fmt.Errorf("keycloak.UserStateByEmail: %w", err)
	}
	if userID == "" {
		return UserMissing, nil
	}
	return c.userState(ctx, saToken, userID)
}

// getUser reads the user with this id, nil when there is none.
func (c *Client) getUser(ctx context.Context, saToken, userID string) ([]byte, error) {
	u := fmt.Sprintf("%s/admin/realms/%s/users/%s", c.addr, c.realm, url.PathEscape(userID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+saToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("keycloak: GET user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
		return nil, fmt.Errorf("keycloak: GET user: %w", err)
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("keycloak: GET user %d: %s", resp.StatusCode, body)
	}
	return body, nil
}

func (c *Client) userState(ctx context.Context, saToken, userID string) (UserState, error) {
	body, err := c.getUser(ctx, saToken, userID)
	switch {
	case err != nil:
		return UserUnknown, err
	case body == nil:
		return UserMissing, nil
	}
	var user struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return UserUnknown, fmt.Errorf("keycloak: decode user: %w", err)
	}
	if user.Enabled == nil {
		return UserUnknown, fmt.Errorf("keycloak: GET user: the answer does not say whether the user is enabled")
	}
	if !*user.Enabled {
		return UserDisabled, nil
	}
	return UserEnabled, nil
}
