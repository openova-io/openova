package keycloak

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// EndUserSessions ends every session the user with this email address holds at
// the sign-in server. No user of that address = nothing to end.
//
// A person who signed in with a code holds no id token, so the browser cannot
// prove to the end-session address whose session it asks to end, and Keycloak
// asks the person to confirm on a page of its own. With no session left it
// goes straight to the return address.
func (c *Client) EndUserSessions(ctx context.Context, email string) error {
	saToken, err := c.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("keycloak.EndUserSessions: %w", err)
	}
	id, _, err := c.findUserByEmail(ctx, saToken, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return fmt.Errorf("keycloak.EndUserSessions: %w", err)
	}
	if id == "" {
		return nil
	}
	u := fmt.Sprintf("%s/admin/realms/%s/users/%s/logout", c.addr, c.realm, url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+saToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("keycloak.EndUserSessions: POST logout: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("keycloak.EndUserSessions: POST logout %d: %s", resp.StatusCode, body)
	}
	return nil
}
