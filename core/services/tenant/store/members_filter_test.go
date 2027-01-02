package store

import (
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Only a row nobody holds is an invitation, and only such a row is bound: a
// member's row never changes hands.
func TestInvitationFilters(t *testing.T) {
	for name, tc := range map[string]struct{ got, want bson.D }{
		"invitations": {invitationsFilter("new@example.test"), bson.D{{Key: "email", Value: "new@example.test"}, {Key: "user_id", Value: ""}}},
		"bind":        {bindFilter("org-a", "r-1"), bson.D{{Key: "_id", Value: "r-1"}, {Key: "tenant_id", Value: "org-a"}, {Key: "user_id", Value: ""}}},
		"row":         {memberFilter("org-a", "r-1"), bson.D{{Key: "_id", Value: "r-1"}, {Key: "tenant_id", Value: "org-a"}}},
		"role": {memberRoleUpdate("new@example.test", "admin"),
			bson.D{{Key: "$set", Value: bson.D{{Key: "email", Value: "new@example.test"}, {Key: "role", Value: "admin"}}}}},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
		}
	}
}
