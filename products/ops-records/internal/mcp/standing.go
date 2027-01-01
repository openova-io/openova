package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// StandingPath is the route at which catalyst-api says whether an agent token still stands:
// whether the person the agent acts for holds now, in the Organization's record, a role such
// a token is issued for (agenttoken.StandingPath there). This service keeps no copy of that
// rule and none of an answer.
const StandingPath = "/api/v1/org/self/agent-standing"

// Standing says whether an agent token still stands; any error refuses the call.
type Standing func(ctx context.Context, bearer string) error

// URLStanding asks catalyst-api at base, with the agent's own token as the bearer: this
// service needs no credential for the question. Only the answer 200 {"stands":true} passes.
// Another status, a redirect, another body or no answer within five seconds is an error.
func URLStanding(base string) Standing {
	client := &http.Client{Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, bearer string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+StandingPath, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Stands bool   `json:"stands"`
			Error  string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
		if resp.StatusCode != http.StatusOK || !out.Stands {
			return fmt.Errorf("catalyst-api answered %d %q", resp.StatusCode, out.Error)
		}
		return nil
	}
}
