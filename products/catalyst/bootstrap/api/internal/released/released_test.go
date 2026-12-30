package released

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

func status(data map[string]string) func() (kubernetes.Interface, error) {
	core := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: "self-sovereign-cutover-status"},
		Data:       data,
	})
	return func() (kubernetes.Interface, error) { return core, nil }
}

func TestTheGate(t *testing.T) {
	const undecided = "undecided"
	cases := map[string]struct {
		fqdn    string
		clients func() (kubernetes.Interface, error)
		want    string // "" open, "released", undecided
	}{
		"before the release":               {"child.example.test", status(map[string]string{"custodyHolder": "", "release.credential-revoke": "done"}), ""},
		"the parent's access is revoked":   {"child.example.test", status(map[string]string{"release.access-revoke": "done"}), "released"},
		"the session key is renewed":       {"child.example.test", status(map[string]string{"release.session-key-renew": "done"}), "released"},
		"released by an earlier version":   {"child.example.test", status(map[string]string{"custodyHolder": "self"}), "released"},
		"a mark that failed":               {"child.example.test", status(map[string]string{"release.access-revoke": "failed"}), ""},
		"no status document":               {"child.example.test", func() (kubernetes.Interface, error) { return fake.NewSimpleClientset(), nil }, undecided},
		"the cluster cannot be asked":      {"child.example.test", func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") }, undecided},
		"an installation without a parent": {"", func() (kubernetes.Interface, error) { return nil, errors.New("not asked") }, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			t.Setenv("CATALYST_OTECH_FQDN", "")
			got := ""
			if err := From(c.clients)(context.Background()); errors.Is(err, ErrReleased) {
				got = "released"
			} else if err != nil {
				got = undecided
			}
			if got != c.want {
				t.Fatalf("the gate answers %q, want %q", got, c.want)
			}
		})
	}
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSignIn(t *testing.T) {
	own, parent, stranger := newKey(t), newKey(t), newKey(t)
	sign := func(k *rsa.PrivateKey) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
			Subject: "owner", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}).SignedString(k)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	open := func(context.Context) error { return nil }
	shut := func(context.Context) error { return ErrReleased }
	blind := func(context.Context) error { return errors.New("no answer") }
	in := func(raw string, parentKey *rsa.PublicKey, c Check) error {
		claims, err := SignIn[jwt.RegisteredClaims](context.Background(), raw, &own.PublicKey, parentKey, c)
		if (err == nil) != (claims.Subject == "owner") {
			t.Fatalf("error %v with the claims %+v", err, claims)
		}
		return err
	}
	if err := in(sign(parent), &parent.PublicKey, open); err != nil {
		t.Errorf("the parent before the release: %v", err)
	}
	if err := in(sign(parent), &parent.PublicKey, shut); !errors.Is(err, ErrReleased) {
		t.Errorf("the parent after the release: %v", err)
	}
	if err := in(sign(parent), &parent.PublicKey, blind); !errors.Is(err, ErrUnknown) || errors.Is(err, ErrReleased) {
		t.Errorf("the parent while the state cannot be read: %v", err)
	}
	for name, c := range map[string]Check{"released": shut, "unknown": blind} {
		if err := in(sign(own), &parent.PublicKey, c); err != nil {
			t.Errorf("the Sovereign's own key, %s: %v", name, err)
		}
		if err := in(sign(own), &own.PublicKey, c); err != nil {
			t.Errorf("the own key published as the parent's, %s: %v", name, err)
		}
		if err := in(sign(stranger), &parent.PublicKey, c); err == nil || errors.Is(err, ErrReleased) || errors.Is(err, ErrUnknown) {
			t.Errorf("a stranger's token, %s: %v", name, err)
		}
	}
}
