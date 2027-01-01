package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// StandingPath is the route at which catalyst-api says whether an agent token still stands:
// whether the person the agent acts for holds now, in the Organization's record, a role such
// a token is issued for (agenttoken.StandingPath there). The catalog keeps no copy of that
// rule and none of an answer.
const StandingPath = "/api/v1/org/self/agent-standing"

// standingLimit is how long one question may take.
const standingLimit = 5 * time.Second

// ErrPersonRefused means that the token is good, but the person its agent acts for no longer
// has the role.
var ErrPersonRefused = errors.New("auth: the agent's person no longer has the role")

// Standing says whether an agent token still stands. ErrPersonRefused and any other error
// refuse the request.
type Standing func(ctx context.Context, token string) error

// URLStanding asks the catalyst-api at the address api, with the agent's own token as the
// bearer: the catalog needs no credential for the question. Only the answer 200
// {"stands":true} passes; 403 is ErrPersonRefused. Another status, a redirect, another body
// or no answer within five seconds is ErrCheckUnavailable.
func URLStanding(client *http.Client, api string) Standing {
	address := strings.TrimRight(api, "/") + StandingPath
	asking := *client
	asking.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(ctx context.Context, token string) error {
		ctx, cancel := context.WithTimeout(ctx, standingLimit)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCheckUnavailable, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := asking.Do(req)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCheckUnavailable, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Stands bool   `json:"stands"`
			Error  string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
		switch {
		case resp.StatusCode == http.StatusOK && out.Stands:
			return nil
		case resp.StatusCode == http.StatusForbidden:
			return fmt.Errorf("%w: catalyst-api answered %q", ErrPersonRefused, out.Error)
		}
		return fmt.Errorf("%w: catalyst-api answered %d %q", ErrCheckUnavailable, resp.StatusCode, out.Error)
	}
}
