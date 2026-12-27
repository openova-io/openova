/*
The push of a generated shared value to the peer regions, against the
PushSecret controller of the pinned External Secrets release (run.sh copies
this file into its package pushsecret and runs it in that suite).

	P1  the shape the library no longer renders: one PushSecret of a generator
	    (IfNotExists) over the own store and the peer's. The peer does not
	    answer at first: the controller generates anew at every retry, so the
	    two stores end with different values, and IfNotExists keeps both.
	P2  the library's shape, the peer not reachable at first: the generator's
	    PushSecret writes the own store only, PushSecret <name>-e<N>-peers
	    (Replace) sends key password-e<N> of the primary's Secret: equal.
	P3  the same with another value in the peer's store before: equal.
	P4  a Secret that still holds the value of the epoch before has no key
	    password-e<N>: nothing reaches the peer until it has.
*/
package pushsecret

import (
	"context"
	"errors"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	esv1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	v1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	genv1alpha1 "github.com/external-secrets/external-secrets/apis/generators/v1alpha1"
	"github.com/external-secrets/external-secrets/generators/v1/password"
	ctest "github.com/external-secrets/external-secrets/pkg/controllers/commontest"
)

const (
	peerPushOwn  = "openbao"
	peerPushPeer = "vault-hw-b"
	peerPushPath = "openova/apps/acme/api-key/e2"
)

// peerPushStore is one region's store: a map, and whether it answers.
type peerPushStore struct {
	mu     sync.Mutex
	down   bool
	values map[string]string
	calls  int
}

func (s *peerPushStore) answer() error {
	s.calls++
	if s.down {
		return errors.New("dial tcp: i/o timeout")
	}
	return nil
}

func (s *peerPushStore) set(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *peerPushStore) value() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[peerPushPath]
}

func (s *peerPushStore) called() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *peerPushStore) GetSecret(_ context.Context, ref esv1.ExternalSecretDataRemoteRef) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []byte(s.values[ref.Key]), s.answer()
}

func (s *peerPushStore) PushSecret(_ context.Context, secret *corev1.Secret, data esv1.PushSecretData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.answer(); err != nil {
		return err
	}
	s.values[data.GetRemoteKey()] = string(secret.Data[data.GetSecretKey()])
	return nil
}

func (s *peerPushStore) SecretExists(_ context.Context, ref esv1.PushSecretRemoteRef) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.answer(); err != nil {
		return false, err
	}
	_, ok := s.values[ref.GetRemoteKey()]
	return ok, nil
}

func (s *peerPushStore) DeleteSecret(context.Context, esv1.PushSecretRemoteRef) error { return nil }
func (s *peerPushStore) Validate() (esv1.ValidationResult, error) {
	return esv1.ValidationResultReady, nil
}
func (s *peerPushStore) GetSecretMap(context.Context, esv1.ExternalSecretDataRemoteRef) (map[string][]byte, error) {
	return nil, nil
}
func (s *peerPushStore) GetAllSecrets(context.Context, esv1.ExternalSecretFind) (map[string][]byte, error) {
	return nil, nil
}
func (s *peerPushStore) Close(context.Context) error { return nil }

var _ = Describe("a generated value shared with the peer regions", Label("peerpush"), func() {
	var (
		ctx       context.Context
		ns        string
		own, peer *peerPushStore
	)

	push := func(name string, policy v1alpha1.PushSecretUpdatePolicy, selector v1alpha1.PushSecretSelector, key string, stores ...string) {
		ps := &v1alpha1.PushSecret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.PushSecretSpec{
				UpdatePolicy:   policy,
				DeletionPolicy: v1alpha1.PushSecretDeletionPolicyNone,
				Selector:       selector,
				Data: []v1alpha1.PushSecretData{{Match: v1alpha1.PushSecretMatch{
					SecretKey: key,
					RemoteRef: v1alpha1.PushSecretRemoteRef{RemoteKey: peerPushPath, Property: "password"},
				}}},
			},
		}
		for _, s := range stores {
			ps.Spec.SecretStoreRefs = append(ps.Spec.SecretStoreRefs, v1alpha1.PushSecretStoreRef{Kind: "SecretStore", Name: s})
		}
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
	}
	generator := func() v1alpha1.PushSecretSelector {
		return v1alpha1.PushSecretSelector{GeneratorRef: &esv1.GeneratorRef{
			APIVersion: genv1alpha1.Group + "/" + genv1alpha1.Version, Kind: genv1alpha1.PasswordKind, Name: "api-key-e2",
		}}
	}
	// materialise is what the ExternalSecret of the primary does.
	materialise := func(data map[string]string) {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "api-key", Namespace: ns}, StringData: data}
		err := k8sClient.Create(ctx, secret)
		if err != nil {
			err = k8sClient.Update(ctx, secret)
		}
		Expect(err).NotTo(HaveOccurred())
	}
	library := func() {
		push("api-key-e2", v1alpha1.PushSecretUpdatePolicyIfNotExists, generator(), "password", peerPushOwn)
		push("api-key-e2-peers", v1alpha1.PushSecretUpdatePolicyReplace,
			v1alpha1.PushSecretSelector{Secret: &v1alpha1.PushSecretSecret{Name: "api-key"}}, "password-e2", peerPushPeer)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		ns, err = ctest.CreateNamespace("peer-push", k8sClient)
		Expect(err).NotTo(HaveOccurred())
		if _, ok := genv1alpha1.GetGeneratorByName(string(genv1alpha1.PasswordKind)); !ok {
			genv1alpha1.Register(string(genv1alpha1.PasswordKind), password.NewGenerator())
		}
		own = &peerPushStore{values: map[string]string{}}
		peer = &peerPushStore{values: map[string]string{}}
		fakeProvider.Reset()
		fakeProvider.WithNew(func(_ context.Context, store esv1.GenericStore, _ client.Client, _ string) (esv1.SecretsClient, error) {
			if store.GetName() == peerPushOwn {
				return own, nil
			}
			return peer, nil
		})
		for _, name := range []string{peerPushOwn, peerPushPeer} {
			Expect(k8sClient.Create(ctx, &esv1.SecretStore{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec:       esv1.SecretStoreSpec{Provider: &esv1.SecretStoreProvider{Fake: &esv1.FakeProvider{Data: []esv1.FakeProviderData{}}}},
			})).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, &genv1alpha1.Password{
			ObjectMeta: metav1.ObjectMeta{Name: "api-key-e2", Namespace: ns},
			Spec:       genv1alpha1.PasswordSpec{Length: 64, AllowRepeat: true},
		})).To(Succeed())
	})

	It("P1 one generator push over both stores leaves two values when the peer does not answer at first", func() {
		peer.set(true)
		push("api-key-e2", v1alpha1.PushSecretUpdatePolicyIfNotExists, generator(), "password", peerPushOwn, peerPushPeer)
		Eventually(own.value, timeout, interval).ShouldNot(BeEmpty())
		peer.set(false)
		Eventually(peer.value, timeout, interval).ShouldNot(BeEmpty())
		Expect(peer.value()).NotTo(Equal(own.value()))
		Consistently(func() bool { return peer.value() != own.value() }, 3*time.Second, interval).Should(BeTrue())
	})

	It("P2 the library's two pushes end equal when the peer does not answer at first", func() {
		peer.set(true)
		library()
		Eventually(own.value, timeout, interval).ShouldNot(BeEmpty())
		materialise(map[string]string{"password": own.value(), "password-e2": own.value()})
		before := peer.called()
		Eventually(peer.called, timeout, interval).Should(BeNumerically(">", before))
		Expect(peer.value()).To(BeEmpty())
		first := own.value()
		peer.set(false)
		Eventually(peer.value, timeout, interval).Should(Equal(first))
		Consistently(func() bool { return peer.value() == first && own.value() == first }, 3*time.Second, interval).Should(BeTrue())
	})

	It("P3 the library's two pushes end equal when the peer already holds another value", func() {
		peer.values[peerPushPath] = "a value the peer region made first"
		library()
		Eventually(own.value, timeout, interval).ShouldNot(BeEmpty())
		materialise(map[string]string{"password": own.value(), "password-e2": own.value()})
		Eventually(peer.value, timeout, interval).Should(Equal(own.value()))
	})

	It("P4 the value of the epoch before never reaches the peer", func() {
		materialise(map[string]string{"password": "the value of epoch 1", "password-e1": "the value of epoch 1"})
		library()
		Eventually(own.value, timeout, interval).ShouldNot(BeEmpty())
		Consistently(peer.value, 3*time.Second, interval).Should(BeEmpty())
		materialise(map[string]string{"password": own.value(), "password-e2": own.value()})
		Eventually(peer.value, timeout, interval).Should(Equal(own.value()))
	})
})
