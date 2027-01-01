package aws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

func TestMatchAccount(t *testing.T) {
	const own = `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>111122223333</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`
	arn := func(account string) []providers.MadeResource {
		return []providers.MadeResource{
			{Type: "aws_s3_bucket", Attributes: map[string]any{"arn": "arn:aws:s3:::a-bucket"}}, // names no account
			{Type: "aws_vpc", Attributes: map[string]any{"arn": "arn:aws:ec2:eu-west-1:" + account + ":vpc/vpc-1"}},
		}
	}
	same := map[string]string{credAccessKey: fixtureCreds().Get(credAccessKey)}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		made   providers.Made
		want   string // "fits", "refused" or "unknown"
	}{
		{"the own account", 200, own, providers.Made{Resources: arn("111122223333")}, "fits"},
		{"another account, also with the kept key", 200, own, providers.Made{Resources: arn("444455556666"), Access: same}, "refused"},
		{"no arn, the kept key", 200, own, providers.Made{Access: same}, "fits"},
		{"no arn, another key", 200, own, providers.Made{Access: map[string]string{credAccessKey: "KEPT"}}, "refused"},
		{"no arn and no key kept", 200, own, providers.Made{}, "untold"},
		{"a key the cloud refuses", 403, "", providers.Made{Resources: arn("111122223333")}, "refused"},
		{"no account named", 200, "<x/>", providers.Made{Resources: arn("111122223333")}, "unknown"},
		{"5xx", 503, "", providers.Made{Resources: arn("111122223333")}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p := New()
			p.client = srv.Client()
			p.sts = func() string { return srv.URL }
			err := p.MatchAccount(context.Background(), fixtureCreds(), tc.made)
			var fe *providers.FieldError
			got := "fits"
			if errors.Is(err, providers.ErrAccountNotRecorded) {
				got = "untold"
			} else if errors.As(err, &fe) {
				got = "refused"
			} else if err != nil {
				got = "unknown"
			}
			if got != tc.want {
				t.Fatalf("%s (%v), want %s", got, err, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), "111122223333") || strings.Contains(err.Error(), "444455556666") || strings.Contains(err.Error(), same[credAccessKey])) {
				t.Errorf("the answer carries a value: %v", err)
			}
		})
	}
}
