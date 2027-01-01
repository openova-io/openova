package keycloak

import (
	"context"
	"encoding/json"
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

func (c *Client) userState(ctx context.Context, saToken, userID string) (UserState, error) {
	u := fmt.Sprintf("%s/admin/realms/%s/users/%s", c.addr, c.realm, url.PathEscape(userID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return UserUnknown, err
	}
	req.Header.Set("Authorization", "Bearer "+saToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return UserUnknown, fmt.Errorf("keycloak: GET user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
		return UserUnknown, fmt.Errorf("keycloak: GET user: %w", err)
	case resp.StatusCode == http.StatusNotFound:
		return UserMissing, nil
	case resp.StatusCode != http.StatusOK:
		return UserUnknown, fmt.Errorf("keycloak: GET user %d: %s", resp.StatusCode, body)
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
