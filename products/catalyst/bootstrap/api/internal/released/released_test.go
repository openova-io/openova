package released

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
			t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", "")
			t.Setenv("CATALYST_HANDOVER_KEY_PATH", "")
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

// TestTheReleaseIsKeptInTwoPlaces: either the status document or the mark on
// the volume refuses the parent, whatever becomes of the other one.
func TestTheReleaseIsKeptInTwoPlaces(t *testing.T) {
	setup := func(t *testing.T) string {
		dir := t.TempDir()
		t.Setenv("SOVEREIGN_FQDN", "child.example.test")
		t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", filepath.Join(dir, "private.pem"))
		return filepath.Join(dir, markFile)
	}
	ask := func(data map[string]string) error { return From(status(data))(context.Background()) }
	open, done := map[string]string{}, map[string]string{"release.access-revoke": "done"}

	t.Run("the mark alone", func(t *testing.T) {
		mark := setup(t)
		if err := ask(open); err != nil {
			t.Fatalf("before the release: %v", err)
		}
		if _, err := os.Lstat(mark); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("an open gate left a mark: %v", err)
		}
		for range 2 { // writing it again changes nothing
			if err := Mark(); err != nil {
				t.Fatal(err)
			}
		}
		if err := ask(open); !errors.Is(err, ErrReleased) {
			t.Fatalf("a new status document without marks: %v", err)
		}
		if err := From(func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") })(context.Background()); !errors.Is(err, ErrReleased) {
			t.Fatalf("no cluster to ask: %v", err)
		}
	})
	t.Run("the document alone, then a new one", func(t *testing.T) {
		mark := setup(t)
		if err := ask(done); !errors.Is(err, ErrReleased) {
			t.Fatalf("after the release: %v", err)
		}
		if _, err := os.Lstat(mark); err != nil {
			t.Fatalf("the refusal wrote no mark: %v", err)
		}
		if err := ask(open); !errors.Is(err, ErrReleased) {
			t.Fatalf("a new status document without marks: %v", err)
		}
	})
	t.Run("a mark that cannot be written", func(t *testing.T) {
		setup(t)
		t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", filepath.Join(t.TempDir(), "absent", "private.pem"))
		if err := ask(done); !errors.Is(err, ErrReleased) {
			t.Fatalf("after the release: %v", err)
		}
	})
	t.Run("a mark that cannot be read", func(t *testing.T) {
		setup(t)
		file := filepath.Join(t.TempDir(), "a-file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CATALYST_HANDOVER_SIGNER_PATH", filepath.Join(file, "private.pem"))
		if err := ask(open); err == nil || errors.Is(err, ErrReleased) {
			t.Fatalf("the gate answers %v", err)
		}
	})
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
