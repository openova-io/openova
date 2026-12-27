// Package handoverlink builds the link that signs the owner of a handed-over
// Sovereign in at its own console, and the payloads of the handover-ready
// event.
//
// The link holds a token of five minutes; the event history lives as long as
// the deployment record. So the history keeps the fact only (FiredPayload), and
// a link is minted for the one reader that asks (Mint) and stored nowhere.
package handoverlink

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

// ErrIncomplete says that the record lacks what a link needs: the Sovereign's
// name, the deployment's ID or the owner's address.
var ErrIncomplete = errors.New("handoverlink: the record names no Sovereign, no ID or no owner")

// Link is a hand-over link and the moment from which it is refused.
type Link struct {
	URL       string
	ExpiresAt time.Time
}

// Entitled says whether the signed-in reader of a record may hold its link.
// The link signs its holder in as the owner, so only the owner may: the right
// to read the record, by a tier or because it names no owner, is not enough.
//
// fqdn is the Sovereign of the record and ownFQDN the one this installation is,
// empty when it is none. A Sovereign gives no link to itself, because its owner
// is signed in there already; for the Sovereigns it is the parent of, the owner
// rule holds as on every parent. One trailing dot of ownFQDN is no part of the
// name, as in handoverjwt.OwnIssuer.
func Entitled(reader *auth.Claims, owner, fqdn, ownFQDN string) bool {
	owner, ownFQDN = strings.TrimSpace(owner), strings.TrimSuffix(strings.TrimSpace(ownFQDN), ".")
	if ownFQDN != "" && strings.EqualFold(strings.TrimSpace(fqdn), ownFQDN) {
		return false
	}
	return reader != nil && owner != "" && strings.EqualFold(strings.TrimSpace(reader.Email), owner)
}

// Mint signs a link for the owner of the deployment.
func Mint(signer *handoverjwt.Signer, fqdn, deploymentID, owner string) (Link, error) {
	fqdn, owner = strings.TrimSpace(fqdn), strings.TrimSpace(owner)
	if signer == nil || fqdn == "" || deploymentID == "" || owner == "" {
		return Link{}, ErrIncomplete
	}
	// Read before the signer reads its own clock: never later than the token's
	// real end.
	expiresAt := time.Now().UTC().Add(handoverjwt.DefaultTTL)
	token, err := signer.MintToken(fqdn, deploymentID, owner, owner)
	if err != nil {
		return Link{}, err
	}
	return Link{URL: "https://console." + fqdn + "/auth/handover?token=" + url.QueryEscape(token), ExpiresAt: expiresAt}, nil
}

// FiredPayload is the message of a handover-ready event as the history keeps
// it: when the hand-over fired (RFC 3339), and no credential.
func FiredPayload(firedAt string) string {
	return payload(map[string]string{"handoverFiredAt": firedAt})
}

// LivePayload is the same message for a page that is open now, with its link.
func LivePayload(firedAt string, link Link) string {
	return payload(map[string]string{
		"handoverFiredAt": firedAt,
		"handoverURL":     link.URL,
		"expiresAt":       link.ExpiresAt.Format(time.RFC3339),
	})
}

// payload cannot fail: a map of strings always marshals.
func payload(fields map[string]string) string {
	b, _ := json.Marshal(fields)
	return string(b)
}
