package local

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

func TestMatchAccount(t *testing.T) {
	given := providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "tcp://runner-a:2375"}}
	if err := (&Provider{}).MatchAccount(context.Background(), given, providers.Made{Access: given.Raw}); err != nil {
		t.Errorf("the same machine driver: %v", err)
	}
	for _, kept := range []map[string]string{nil, {credRunnerSocket: "tcp://runner-b:2375"}} {
		err := (&Provider{}).MatchAccount(context.Background(), given, providers.Made{Access: kept})
		var fe *providers.FieldError
		if !errors.As(err, &fe) || fe.Field != credRunnerSocket || strings.Contains(err.Error(), "runner-") {
			t.Errorf("another machine driver (%v): %v", kept, err)
		}
	}
}
