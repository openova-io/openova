package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.AccountMatcher = (*Provider)(nil)

// MatchAccount implements providers.AccountMatcher. The arn of a resource names
// the account it stands in; GetCallerIdentity, which no policy can deny, names
// the one of the key. A state without an arn is matched by the key itself; where
// that key is not kept, nothing tells the account (providers.ErrAccountNotRecorded).
func (p *Provider) MatchAccount(ctx context.Context, creds providers.ProviderCreds, made providers.Made) error {
	status, body, _, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return &providers.FieldError{Field: credAccessKey, Message: "the cloud does not accept this access key"}
	default:
		return fmt.Errorf("the security token service answered with status %d", status)
	}
	var who struct {
		Account string `xml:"GetCallerIdentityResult>Account"`
	}
	if err := xml.Unmarshal(body, &who); err != nil || !isAccount(who.Account) {
		return fmt.Errorf("the security token service named no account")
	}
	named := false
	for _, r := range made.Resources {
		// arn:<partition>:<service>:<region>:<account>:<resource>
		part := strings.SplitN(r.Attribute("arn"), ":", 6)
		if len(part) != 6 || !isAccount(part[4]) {
			continue
		}
		if part[4] == who.Account {
			return nil
		}
		named = true
	}
	if named {
		return &providers.FieldError{Field: credAccessKey, Message: "this access key belongs to another account than the one the installation's objects stand in"}
	}
	if made.SameAccess(creds, credAccessKey) {
		return nil
	}
	other := &providers.FieldError{Field: credAccessKey, Message: "the installation's state names no account, and this is not the access key it was made with"}
	if !made.Kept(credAccessKey) {
		return errors.Join(other, providers.ErrAccountNotRecorded)
	}
	return other
}

// isAccount reports whether s is an account id: twelve digits.
func isAccount(s string) bool {
	return len(s) == 12 && strings.Trim(s, "0123456789") == ""
}
