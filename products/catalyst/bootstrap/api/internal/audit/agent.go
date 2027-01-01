package audit

import "context"

// Agent says which agent acts, by which token, for whom and where. Each of
// its fields is a field of every Event that is published while it acts.
type Agent struct {
	// Name is the subject of the agent's token: agent:<organization>/<agent>.
	Name string `json:"agent,omitempty"`
	// ActingPerson is the email address of the person the agent acts for;
	// empty for an agent that acts for none.
	ActingPerson string `json:"actingPerson,omitempty"`
	// TokenID is the identifier (jti) of the token. The event of the token's
	// issue carries the same one.
	TokenID string `json:"tokenId,omitempty"`
	// Environment is the one Environment the token changes something in.
	Environment string `json:"environment,omitempty"`
}

type agentKey struct{}

// WithAgent returns a context whose events name a: the Bus writes it into
// every event published with that context, so no route has to.
func WithAgent(ctx context.Context, a Agent) context.Context {
	return context.WithValue(ctx, agentKey{}, a)
}

// agentOf returns the agent of ctx, or the zero value.
func agentOf(ctx context.Context) Agent {
	a, _ := ctx.Value(agentKey{}).(Agent)
	return a
}
