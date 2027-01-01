package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/orgname"
)

func TestAddressRefusal(t *testing.T) {
	const refused = "o@\u0645\u062b\u0627\u06441.example"
	down := errors.New("database is down")
	for name, tc := range map[string]struct {
		email   string
		user    *store.User
		err     error
		want    string
		wantErr error
	}{
		"an ordinary address needs no look-up":        {email: "o@a.example", err: down},
		"a new person with a refused address":         {email: refused, want: orgname.NotAnAddress},
		"a person who already signed in with it":      {email: refused, user: &store.User{Email: refused}},
		"a refused address while the database is out": {email: refused, err: down, wantErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := addressRefusal(context.Background(), tc.email, func(_ context.Context, email string) (*store.User, error) {
				if email != tc.email {
					t.Errorf("looked up %q, want %q", email, tc.email)
				}
				return tc.user, tc.err
			})
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("got %q, %v, want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
