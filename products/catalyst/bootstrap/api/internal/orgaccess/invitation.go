package orgaccess

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// acceptWithin bounds what an acceptance may add to a sign-in.
const acceptWithin = 10 * time.Second

// acceptInvitation makes the invitation of the person p, who signs in, a
// membership, and answers as RefusalOf. The record's file is newer than the
// object p was read from: an invitation withdrawn or ended there is refused,
// except to a person who is a member without it. Any other fault refuses nobody, because the invitation can still be accepted:
// it is logged, and the next sign-in asks again.
func (a Records) acceptInvitation(ctx context.Context, scope Scope, p person, email string) (status int, code, detail string) {
	ctx, cancel := context.WithTimeout(ctx, acceptWithin)
	defer cancel()
	err := a.Accept(ctx, p.object, email)
	gone := errors.Is(err, intent.ErrInvitationEnded) || errors.Is(err, intent.ErrNotInvited)
	switch {
	case gone && a.added(scope, email):
	case errors.Is(err, intent.ErrInvitationEnded):
		return http.StatusForbidden, orgmembers.InvitationEnded, orgmembers.InvitationEndedText
	case errors.Is(err, intent.ErrNotInvited):
		return a.refusal(scope, person{}, nil, rightRead)
	case err != nil:
		a.Log.Error("org membership: the invitation was not accepted in the record; the next sign-in asks again", "org", scope.Org, "err", orgname.RedactedError(err))
	}
	return 0, "", ""
}
