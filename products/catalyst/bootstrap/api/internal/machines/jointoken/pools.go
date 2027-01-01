package jointoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What the pools of a region read and what tells how their token stands.
const (
	// PoolSecret holds the token (TokenKey) and its end (ExpiresKey) of the
	// region's pools with bounds. The Composition of the NodePool names it in the
	// environment of the pool's Workspace, and nothing else reads it.
	PoolSecret = "k3s-join-pools" //nolint:gosec // G101: a name, not a credential
	TokenKey   = "token"
	ExpiresKey = "expires"
	// RecordConfigMap says which tokens were made and until when each is good.
	// It holds no token.
	RecordConfigMap = "join-tokens"
	RecordKey       = "pools.json"
)

// The times of the token of the pools. They are constants and no setting: the
// module of each pack refuses a token that ends more than 24 hours ahead, and
// the admission policy of the chart refuses to store one.
const (
	// PoolLife is how long a token of the pools is good.
	PoolLife = 22 * time.Hour
	// PoolRenew is how much of its life is left when the next one is made. The
	// cloud's start data is written again within minutes of that, so a machine
	// never starts with less than this, less those minutes, and a renewal may
	// fail for as long before a machine is refused.
	PoolRenew = 11 * time.Hour
	// poolLook is the time between two looks.
	poolLook = time.Minute
	// poolIdle is how long no pool may want a token before the tokens go.
	poolIdle = 30 * time.Minute
	// seenEvery is how often the record says that its maker works.
	seenEvery = 10 * time.Minute
	// RecordFresh is how old the record may be: older, its maker does not work.
	RecordFresh = 30 * time.Minute
)

// Record is what the maker of the pools' token writes about it.
type Record struct {
	// SeenAt is when the maker last said that it works.
	SeenAt metav1.Time `json:"seenAt"`
	// Tokens are the living tokens, the oldest first. The last is the one a
	// machine gets that starts now.
	Tokens []RecordToken `json:"tokens,omitempty"`
	// IdleSince is set while no pool of the region wants a token.
	IdleSince *metav1.Time `json:"idleSince,omitempty"`
	// Problem is why the last look did not end well; "" when it did.
	Problem string `json:"problem,omitempty"`
}

// RecordToken is one token by its id.
type RecordToken struct {
	ID        string      `json:"id"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// ParseRecord reads the record of a ConfigMap RecordConfigMap.
func ParseRecord(cm *corev1.ConfigMap) (Record, error) {
	var r Record
	if err := json.Unmarshal([]byte(cm.Data[RecordKey]), &r); err != nil {
		return Record{}, fmt.Errorf("the record %s/%s does not parse: %w", cm.Namespace, cm.Name, err)
	}
	return r, nil
}

// Ready reports whether a pool with bounds can be asked for: the maker works
// and its last look ended well. A reason is for a person.
func (r Record) Ready(now time.Time) (bool, string) {
	switch {
	case now.Sub(r.SeenAt.Time) > RecordFresh:
		return false, "the controller that renews the join token of the pools last reported at " + r.SeenAt.UTC().Format(time.RFC3339)
	case r.Problem != "":
		return false, r.Problem
	}
	return true, ""
}

// Expires is the end of the newest token; the zero time when there is none.
func (r Record) Expires() time.Time {
	if len(r.Tokens) == 0 {
		return time.Time{}
	}
	return r.Tokens[len(r.Tokens)-1].ExpiresAt.Time
}

// Pools keeps the one join token of the region's node pools with bounds: it
// makes the first within a minute of the first such pool, the next one when half
// of the life of the current one is gone, and removes each at its own end. A
// renewal never takes an earlier token away. It runs on the leader; a second
// one that runs all the same loses the write of the record before it makes a
// token, or the write of PoolSecret after, and then takes its token back.
type Pools struct {
	Cluster
	Reader client.Reader // reads from the API server, not from a cache
	Events record.EventRecorder
}

// NeedLeaderElection keeps the loop on the leader.
func (p *Pools) NeedLeaderElection() bool { return true }

// Start looks at once and then every minute until ctx ends.
func (p *Pools) Start(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if err := p.Pass(ctx); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "keep the join token of the node pools")
		}
		timer.Reset(poolLook)
	}
}

// Pass makes one look and writes down how it ended.
func (p *Pools) Pass(ctx context.Context) error {
	s := &poolPass{Pools: p}
	if err := s.load(ctx); err != nil {
		return err // nothing was changed; without the record nothing may be
	}
	before, old := s.rec.Problem, s.rec
	problem := s.step(ctx)
	if s.lost {
		return problem // another maker works: the record is its own
	}
	s.rec.Problem = ""
	if problem != nil {
		s.rec.Problem = problem.Error()
	}
	if s.rec.Problem != "" && s.rec.Problem != before && p.Events != nil {
		p.Events.Event(s.cm, corev1.EventTypeWarning, "JoinTokenNotRenewed", s.rec.Problem)
	}
	if s.saved && equal(old, s.rec) && p.now().Sub(s.rec.SeenAt.Time) < seenEvery {
		return problem
	}
	return errors.Join(problem, s.save(ctx))
}

func equal(a, b Record) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

// poolPass is one look.
type poolPass struct {
	*Pools
	cm    *corev1.ConfigMap
	rec   Record
	saved bool // the record is in the cluster
	lost  bool // another maker wrote the record meanwhile
}

func (s *poolPass) load(ctx context.Context) error {
	s.cm = &corev1.ConfigMap{}
	err := s.Reader.Get(ctx, types.NamespacedName{Namespace: Namespace, Name: RecordConfigMap}, s.cm)
	if apierrors.IsNotFound(err) {
		s.cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: RecordConfigMap,
			Labels: map[string]string{labelManagedBy: ManagedBy}}}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the record of the join tokens: %w", err)
	}
	s.saved = true
	if s.rec, err = ParseRecord(s.cm); err != nil {
		// The ids in it are lost; those tokens end by themselves, and the one the
		// pools use is taken up again from its Secret.
		ctrl.LoggerFrom(ctx).Error(err, "the record of the join tokens is written anew")
		s.rec, s.saved = Record{}, false
	}
	return nil
}

// save writes the record. The version that was read goes with it, so of two
// makers one is refused here.
func (s *poolPass) save(ctx context.Context) error {
	s.rec.SeenAt = metav1.NewTime(s.now().UTC().Truncate(time.Second))
	data, err := json.Marshal(s.rec)
	if err != nil {
		return err
	}
	s.cm.Data = map[string]string{RecordKey: string(data)}
	if s.cm.ResourceVersion == "" {
		err = s.Client.Create(ctx, s.cm)
	} else {
		err = s.Client.Update(ctx, s.cm)
	}
	if err != nil {
		s.lost = apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
		return fmt.Errorf("write the record of the join tokens: %w", err)
	}
	s.saved = true
	return nil
}

func (s *poolPass) step(ctx context.Context) error {
	wanted, err := s.wanted(ctx)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{}
	err = s.Reader.Get(ctx, types.NamespacedName{Namespace: Namespace, Name: PoolSecret}, secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = nil
	case err != nil:
		return fmt.Errorf("read the join token of the pools: %w", plain(err))
	}
	if !wanted {
		return s.idle(ctx, secret)
	}
	s.rec.IdleSince = nil
	current, left := s.sweep(ctx, secret)
	if secret == nil && left != nil {
		// Whoever took the Secret away ends every token: no new one before that.
		return left
	}
	if current != nil && current.ExpiresAt.Sub(s.now()) > PoolRenew {
		there, err := s.alive(ctx, current.ID, current.ExpiresAt.Time)
		if err != nil || there {
			return errors.Join(left, err)
		}
		// A person took it out of the cluster: the pools get another one.
	}
	// A token that could not be removed is told and does not hold the next one up.
	return errors.Join(left, s.renew(ctx, secret))
}

// idle takes every token back once no pool wanted one for a while.
func (s *poolPass) idle(ctx context.Context, secret *corev1.Secret) error {
	if len(s.rec.Tokens) == 0 && secret == nil {
		s.rec.IdleSince = nil
		return nil
	}
	if s.rec.IdleSince == nil {
		at := metav1.NewTime(s.now().UTC().Truncate(time.Second))
		s.rec.IdleSince = &at
	}
	if s.now().Sub(s.rec.IdleSince.Time) < poolIdle {
		return nil
	}
	if secret != nil {
		if t, ok := published(secret); ok && !slices.ContainsFunc(s.rec.Tokens, sameID(t.ID)) {
			s.rec.Tokens = append(s.rec.Tokens, t)
		}
	}
	if err := s.drop(ctx, func(int) bool { return true }); err != nil {
		return err
	}
	if secret != nil {
		if err := s.Client.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("remove the join token of the pools: %w", plain(err))
		}
	}
	s.rec.IdleSince = nil
	return nil
}

// sweep removes the tokens that ended and those of a renewal that broke off,
// and gives the one the pools use; nil when there is none. The error names what
// could not be removed.
func (s *poolPass) sweep(ctx context.Context, secret *corev1.Secret) (*RecordToken, error) {
	used := -1
	if secret != nil {
		if t, ok := published(secret); ok {
			if used = slices.IndexFunc(s.rec.Tokens, sameID(t.ID)); used < 0 {
				// The record lost it: it is taken up again with its own end.
				s.rec.Tokens = append(s.rec.Tokens, t)
				used = len(s.rec.Tokens) - 1
			}
		}
	}
	// Without the Secret nothing is in use: a person took it away to end every
	// token of the pools at once, or the first one was never published. Beside the
	// one in use only an earlier one may be held by a machine, and it ends earlier.
	var id string
	var end time.Time
	if used >= 0 {
		id, end = s.rec.Tokens[used].ID, s.rec.Tokens[used].ExpiresAt.Time
	}
	err := s.drop(ctx, func(i int) bool {
		t := s.rec.Tokens[i]
		return !s.now().Before(t.ExpiresAt.Time) || t.ID != id && !t.ExpiresAt.Time.Before(end)
	})
	if i := slices.IndexFunc(s.rec.Tokens, sameID(id)); id != "" && i >= 0 {
		return &s.rec.Tokens[i], err
	}
	return nil, err
}

// drop removes the recorded tokens which says so, from the cluster first and
// then from the record: one that could not be removed stays named.
func (s *poolPass) drop(ctx context.Context, which func(i int) bool) error {
	var keep []RecordToken
	var errs []error
	for i, t := range s.rec.Tokens {
		if which(i) {
			err := s.remove(ctx, t.ID)
			if err == nil {
				continue
			}
			errs = append(errs, err)
		}
		keep = append(keep, t)
	}
	s.rec.Tokens = keep
	return errors.Join(errs...)
}

// renew makes the next token. Its id is written down before the token exists,
// so one that is never published is found and removed by the next look. The
// pools get it with its end in one write, and the earlier one stays good until
// its own end.
func (s *poolPass) renew(ctx context.Context, secret *corev1.Secret) error {
	t := newToken(s.now().Add(PoolLife))
	full, err := s.full(t)
	if err != nil {
		return err
	}
	s.rec.Tokens = append(s.rec.Tokens, RecordToken{ID: t.id, ExpiresAt: metav1.NewTime(t.end)})
	if err := s.save(ctx); err != nil {
		return err
	}
	if err := s.store(ctx, t, "joins the machines of the node pools with bounds of this region"); err != nil {
		return err
	}
	data := map[string][]byte{TokenKey: []byte(full), ExpiresKey: []byte(t.end.Format(time.RFC3339))}
	if secret == nil {
		err = s.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: PoolSecret,
			Labels: map[string]string{labelManagedBy: ManagedBy}}, Type: corev1.SecretTypeOpaque, Data: data})
	} else {
		secret.Data = data
		err = s.Client.Update(ctx, secret)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		// Another maker gave the pools its token meanwhile, and its record may not
		// name this one.
		return errors.Join(fmt.Errorf("give the join token %s to the pools: %w", t.id, plain(err)), s.remove(ctx, t.id))
	}
	if err != nil {
		return fmt.Errorf("give the join token %s to the pools: %w", t.id, plain(err))
	}
	ctrl.LoggerFrom(ctx).Info("the node pools have a new join token", "id", t.id, "ends", t.end)
	return nil
}

func sameID(id string) func(RecordToken) bool {
	return func(t RecordToken) bool { return t.ID == id }
}

// published reads the id and the end of the token the pools use; false when the
// Secret does not hold one.
func published(secret *corev1.Secret) (RecordToken, bool) {
	end, err := time.Parse(time.RFC3339, string(secret.Data[ExpiresKey]))
	text := string(secret.Data[TokenKey])
	// K10<64>::<id>.<secret>
	if err != nil || len(text) != 3+64+2+idLength+1+secretLength {
		return RecordToken{}, false
	}
	return RecordToken{ID: text[3+64+2 : 3+64+2+idLength], ExpiresAt: metav1.NewTime(end)}, true
}

// workspaces is the kind a pool's machines are made by.
var workspaces = schema.GroupVersionKind{Group: "opentofu.m.upbound.io", Version: "v1beta1", Kind: "WorkspaceList"}

// wanted reports whether a Workspace of the region reads the token. A region
// without the kind has no pools. A pool that is being removed still wants it.
func (s *poolPass) wanted(ctx context.Context) (bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(workspaces)
	err := s.Reader.List(ctx, list, client.InNamespace(Namespace))
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("list the Workspaces of the region: %w", err)
	}
	for _, w := range list.Items {
		env, _, _ := unstructured.NestedSlice(w.Object, "spec", "forProvider", "env")
		for _, e := range env {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if name, _, _ := unstructured.NestedString(m, "secretKeyRef", "name"); name == PoolSecret {
				return true, nil
			}
		}
	}
	return false, nil
}
