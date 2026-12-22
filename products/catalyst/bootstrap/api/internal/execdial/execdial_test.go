package execdial

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const owner = "owner@example.test"

// clusters is a cache of one cluster "c1": cfg nil is a cluster registered
// with ready-made clients.
type clusters struct{ cfg *rest.Config }

func (c clusters) RestConfigFor(id string) (*rest.Config, error) {
	if id != "c1" || c.cfg == nil {
		return nil, errors.New("no captured configuration")
	}
	return c.cfg, nil
}

func (c clusters) DynamicClientFor(id string) (dynamic.Interface, error) {
	if id != "c1" {
		return nil, errors.New("not registered")
	}
	return nil, nil
}

func TestConfig(t *testing.T) {
	own := &rest.Config{Host: "https://own", BearerTokenFile: "/token"}
	remote := &rest.Config{Host: "https://remote", BearerToken: "delivered"}
	inCluster := func() (*rest.Config, error) { return own, nil }
	session := &auth.Claims{Email: owner, Groups: []string{"system:masters"}}

	for name, tc := range map[string]struct {
		cache      clusters
		id         string
		claims     *auth.Claims
		host, user string
		refused    bool
	}{
		"the own cluster is dialed as the person":              {clusters{own}, "c1", session, "https://own", "oidc:" + owner, false},
		"a self-registered own cluster too":                    {clusters{}, "c1", session, "https://own", "oidc:" + owner, false},
		"a delivered kubeconfig keeps its credential":          {clusters{remote}, "c1", session, "https://remote", "", false},
		"a cluster the cache does not hold is refused":         {clusters{own}, "c2", session, "", "", true},
		"no claims: never the identity of the Pod":             {clusters{own}, "c1", nil, "", "", true},
		"a session without e-mail: never that identity either": {clusters{own}, "c1", &auth.Claims{Tier: "owner"}, "", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Config(tc.cache, tc.id, tc.claims, owner, inCluster)
			if tc.refused {
				if err == nil {
					t.Fatalf("dials %s as %q; want a refusal", got.Host, got.Impersonate.UserName)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Host != tc.host || got.Impersonate.UserName != tc.user {
				t.Errorf("dials %s as %q; want %s as %q", got.Host, got.Impersonate.UserName, tc.host, tc.user)
			}
			if len(got.Impersonate.Groups) != 0 || len(got.Impersonate.Extra) != 0 || got.Impersonate.UID != "" {
				t.Errorf("impersonates more than the user: %+v", got.Impersonate)
			}
		})
	}
	if own.Impersonate.UserName != "" {
		t.Error("the configuration of the cache was changed: every later client would act as this person")
	}
}

func TestNoSessionNamesASystemIdentity(t *testing.T) {
	for _, email := range []string{"system:masters", "system:admin", "system:kube-controller-manager",
		"system:serviceaccount:kube-system:default", " system:masters "} {
		for _, registered := range []string{"", owner, email} {
			got, err := User(&auth.Claims{Email: email}, registered)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(got, "oidc:") {
				t.Errorf("e-mail %q, owner %q: impersonates %q", email, registered, got)
			}
		}
	}
}

func TestTheOwnerIsNamedAsRegistered(t *testing.T) {
	for email, want := range map[string]string{
		"Owner@Example.TEST": "oidc:" + owner,
		"other@example.test": "oidc:other@example.test",
	} {
		if got, err := User(&auth.Claims{Email: email}, " "+owner+" "); err != nil || got != want {
			t.Errorf("e-mail %q: %q, %v; want %q", email, got, err, want)
		}
	}
}

func TestFailure(t *testing.T) {
	if err := Failure(utilexec.CodeExitError{Err: errors.New("exit 130"), Code: 130}); err != nil {
		t.Errorf("a shell that exited 130 is reported as a failed stream: %v", err)
	}
	if err := Failure(nil); err != nil {
		t.Errorf("a normal end is reported as %v", err)
	}
	if refused := errors.New("forbidden"); !errors.Is(Failure(refused), refused) {
		t.Error("a refused stream is not reported")
	}
}

func TestCloseReasonFitsACloseFrame(t *testing.T) {
	if got := CloseReason(errors.New("container not found")); got != "container not found" {
		t.Errorf("a short reason became %q", got)
	}
	for _, s := range []string{strings.Repeat("a", 500), strings.Repeat("\u00e9", 200), "a" + strings.Repeat("\u00e9", 200), "\xff" + strings.Repeat("b", 300)} {
		got := CloseReason(errors.New(s))
		if len(got) > maxCloseReason || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
			t.Errorf("%d bytes, valid %v: %q", len(got), utf8.ValidString(got), got)
		}
	}
}
