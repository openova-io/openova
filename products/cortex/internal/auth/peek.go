package auth

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Peek returns the kid of a compact token's header, its subject and its identifier (jti), read
// WITHOUT any check, for the log line of a refusal only: never decide anything on them. The
// subject is the claim sub; without one, an agent token's "agent:<org_id>/<agent>". A part that
// does not parse gives "".
func Peek(compact string) (kid, subject, id string) {
	parts := strings.Split(compact, ".")
	if len(parts) != 3 {
		return "", "", ""
	}
	var h struct {
		Kid string `json:"kid"`
	}
	if b, err := base64.RawURLEncoding.DecodeString(parts[0]); err == nil && json.Unmarshal(b, &h) == nil {
		kid = h.Kid
	}
	var c struct {
		Sub   string `json:"sub"`
		Org   string `json:"org_id"`
		Agent string `json:"agent"`
		ID    string `json:"jti"`
	}
	if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil && json.Unmarshal(b, &c) == nil {
		subject, id = c.Sub, c.ID
		if subject == "" && c.Org != "" && c.Agent != "" {
			subject = "agent:" + c.Org + "/" + c.Agent
		}
	}
	return kid, subject, id
}
