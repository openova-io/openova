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

// UserIDByName finds the account of exactly this user name in the realm whose
// users are at usersURL. An answer that is not a list of accounts is an error,
// never "there is none"; an account whose name only resembles the one asked for
// is another person's and is passed over.
func UserIDByName(ctx context.Context, hc *http.Client, usersURL, token, username string) (id string, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usersURL+"?username="+url.QueryEscape(username)+"&exact=true", nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("keycloak GET users: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("keycloak: GET users HTTP %d", resp.StatusCode)
	}
	var users []User
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&users); err != nil {
		return "", false, fmt.Errorf("keycloak: GET users: the answer is no list of accounts: %w", err)
	}
	if users == nil {
		return "", false, fmt.Errorf("keycloak: GET users: the answer is no list of accounts")
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, username) {
			return strings.TrimSpace(u.ID), true, nil
		}
	}
	return "", false, nil
}
