package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// KeyVault keeps the keys given for one deployment, sealed, under its id. The
// production one is OpenBao (internal/modelkeys, InstallKeys).
type KeyVault interface {
	// Seal writes sealed as the one entry of id, over an earlier one. An error
	// that wraps ErrNothingSealed says that no byte of it reached the store.
	Seal(ctx context.Context, id string, sealed []byte) error
	// Open reads the entry of id; ErrNoKeptKeys when the store answers that it
	// holds none. Any other error says nothing about the entry.
	Open(ctx context.Context, id string) ([]byte, error)
	// Remove takes every version of the entry of id away; one that is not
	// there is not an error.
	Remove(ctx context.Context, id string) error
}

var (
	// ErrNoKeptKeys: the secret store holds no keys for the deployment.
	ErrNoKeptKeys = errors.New("the secret store holds no keys for this deployment")
	// ErrNothingSealed: the secret store was not reached for the write.
	ErrNothingSealed = errors.New("nothing was written to the secret store")
	// ErrKeysInUse: the deployment moved since the caller of EndIf judged it.
	ErrKeysInUse  = errors.New("a wipe or a retry took the deployment since it was judged; its keys stay")
	errUnreadable = errors.New("the entry of the secret store cannot be read")
	errKeysStay   = errors.New("the secret store did not confirm that the keys kept for it are removed; it is tried again")
	errNoKeyVault = fmt.Errorf("%w: this process has no secret store", ErrNothingSealed)
)

// keyVault is atomic for the same reason as modelKeyIssuer.
var keyVault atomic.Pointer[KeyVault]

// SetKeyVault registers v as the store of the keys given for a deployment.
func SetKeyVault(v KeyVault) { keyVault.Store(&v) }

type noVault struct{}

func (noVault) Seal(context.Context, string, []byte) error   { return errNoKeyVault }
func (noVault) Open(context.Context, string) ([]byte, error) { return nil, errNoKeyVault }
func (noVault) Remove(context.Context, string) error         { return errNoKeyVault }

func theKeyVault() KeyVault {
	if v := keyVault.Load(); v != nil && *v != nil {
		return *v
	}
	return noVault{}
}

// KeptKeysBounds are the times of KeptKeys: Call for one call of the store;
// Start for the tries at the start of the process, which may be up before the
// store is, First apart and then doubled up to a minute; Again between two
// tries of a removal that was not confirmed; Failed for how long the keys of a
// deployment that failed stay for a second try.
type KeptKeysBounds struct{ Call, Start, First, Again, Failed time.Duration }

var keptKeysBounds atomic.Pointer[KeptKeysBounds]

func init() {
	SetKeptKeysBounds(KeptKeysBounds{Call: 20 * time.Second, Start: 30 * time.Minute, First: 2 * time.Second, Again: 10 * time.Minute, Failed: 24 * time.Hour})
}

// SetKeptKeysBounds sets the times of KeptKeys and returns the ones before.
func SetKeptKeysBounds(b KeptKeysBounds) *KeptKeysBounds { return keptKeysBounds.Swap(&b) }

// givenKeys is what the vault holds: every value of a Request that the stored
// record leaves out and a run of the installation, or of its wipe, needs.
type givenKeys struct {
	Credentials            map[string]string            `json:"credentials,omitempty"`
	CredentialsByProvider  map[string]map[string]string `json:"credentialsByProvider,omitempty"`
	ObjectStorageAccessKey string                       `json:"objectStorageAccessKey,omitempty"`
	ObjectStorageSecretKey string                       `json:"objectStorageSecretKey,omitempty"`
	DynadotAPIKey          string                       `json:"dynadotAPIKey,omitempty"`
	DynadotAPISecret       string                       `json:"dynadotAPISecret,omitempty"`
	GHCRPullToken          string                       `json:"ghcrPullToken,omitempty"`
	HarborRobotToken       string                       `json:"harborRobotToken,omitempty"`
	KubeconfigBearerToken  string                       `json:"kubeconfigBearerToken,omitempty"`
	HandoverJWTPublicKey   string                       `json:"handoverJWTPublicKey,omitempty"`
}

// givenKeysOf takes the keys out of req. The marker of a value the record left
// out is no value.
func givenKeysOf(req Request) givenKeys {
	real := func(v string) string {
		if v == RedactedMarker {
			return ""
		}
		return v
	}
	values := func(in map[string]string) map[string]string {
		out := maps.Clone(in)
		maps.DeleteFunc(out, func(_, v string) bool { return v == RedactedMarker })
		return out
	}
	g := givenKeys{
		Credentials:            values(req.Credentials),
		ObjectStorageAccessKey: real(req.ObjectStorageAccessKey),
		ObjectStorageSecretKey: real(req.ObjectStorageSecretKey),
		DynadotAPIKey:          real(req.DynadotAPIKey),
		DynadotAPISecret:       real(req.DynadotAPISecret),
		GHCRPullToken:          real(req.GHCRPullToken),
		HarborRobotToken:       real(req.HarborRobotToken),
		KubeconfigBearerToken:  real(req.KubeconfigBearerToken),
		HandoverJWTPublicKey:   req.HandoverJWTPublicKey,
	}
	for name, creds := range req.CredentialsByProvider {
		if g.CredentialsByProvider == nil {
			g.CredentialsByProvider = map[string]map[string]string{}
		}
		g.CredentialsByProvider[name] = values(creds)
	}
	return g
}

// into puts the keys into req, the request of deployment id read from its
// record, over the markers that stand there.
func (g givenKeys) into(req *Request, id string) {
	req.DeploymentID = id
	req.Credentials, req.CredentialsByProvider = g.Credentials, g.CredentialsByProvider
	req.ObjectStorageAccessKey, req.ObjectStorageSecretKey = g.ObjectStorageAccessKey, g.ObjectStorageSecretKey
	req.DynadotAPIKey, req.DynadotAPISecret = g.DynadotAPIKey, g.DynadotAPISecret
	req.GHCRPullToken, req.HarborRobotToken = g.GHCRPullToken, g.HarborRobotToken
	req.KubeconfigBearerToken, req.HandoverJWTPublicKey = g.KubeconfigBearerToken, g.HandoverJWTPublicKey
}

// KeyOwner is a deployment as KeptKeys sees it. No function is called with a
// lock of the deployment held.
type KeyOwner struct {
	ID  string
	Log *slog.Logger
	// State is the status of the deployment and when its last work ended;
	// false when the process no longer holds it.
	State func() (status string, ended time.Time, held bool)
	// Save writes the record, with the mark KeptKeys.Marked.
	Save func() error
	// Fill calls fill with the deployment's request, under its lock.
	Fill func(fill func(*Request))
}

// KeptKeys follows the sealed entry of the keys given for one deployment. The
// record carries only the mark. The mark is written before the entry and taken
// away after the entry's removal was confirmed, so no entry stands without a
// record that names it (a write-ahead mark, a removal repeated until confirmed).
type KeptKeys struct {
	marked atomic.Bool // the record's mark: the store may hold an entry
	filled atomic.Bool // the request in memory holds what the entry holds

	work   sync.Mutex // one step with the store and its bookkeeping at a time
	ending bool       // End was asked: a failed deployment keeps them no longer
	again  time.Time  // no removal is tried before
	timer  *time.Timer
}

// Marked is the mark of the record.
func (k *KeptKeys) Marked() bool { return k.marked.Load() }

// SetMark takes the mark over from a record that was read.
func (k *KeptKeys) SetMark(marked bool) { k.marked.Store(marked) }

func callBound() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), keptKeysBounds.Load().Call)
}

// Seal keeps the keys of req for o. inMemory says that the deployment's own
// request holds them too. On an error the store holds no new entry, or the mark
// stays and Settle removes what may have landed; an earlier entry stays marked.
func (k *KeptKeys) Seal(o KeyOwner, req Request, inMemory bool) error {
	k.work.Lock()
	defer k.work.Unlock()
	sealed, err := json.Marshal(givenKeysOf(req))
	if err != nil {
		return fmt.Errorf("the keys cannot be written: %w", err)
	}
	before := k.marked.Swap(true)
	if err := o.Save(); err != nil {
		k.marked.Store(before)
		return fmt.Errorf("the record cannot be saved: %w", err)
	}
	ctx, cancel := callBound()
	defer cancel()
	if err := theKeyVault().Seal(ctx, o.ID, sealed); err != nil {
		if !before && (errors.Is(err, ErrNothingSealed) || k.remove(o) == nil) {
			k.marked.Store(false)
			if saveErr := o.Save(); saveErr != nil {
				o.Log.Warn("kept keys: the record keeps a mark of an entry that is not there", "id", o.ID, "err", saveErr)
			}
		}
		return err
	}
	k.filled.Store(inMemory)
	k.ending = false
	return nil
}

// Open puts the kept keys into the deployment's request; nothing to do when no
// entry is marked or the request holds them. ErrNoKeptKeys: the store holds
// none, and the mark is gone.
func (k *KeptKeys) Open(o KeyOwner) error {
	k.work.Lock()
	defer k.work.Unlock()
	if !k.marked.Load() || k.filled.Load() {
		return nil
	}
	ctx, cancel := callBound()
	defer cancel()
	sealed, err := theKeyVault().Open(ctx, o.ID)
	if errors.Is(err, ErrNoKeptKeys) {
		k.marked.Store(false)
		if saveErr := o.Save(); saveErr != nil {
			o.Log.Warn("kept keys: the record keeps a mark of an entry that is not there", "id", o.ID, "err", saveErr)
		}
	}
	if err != nil {
		return err
	}
	var g givenKeys
	if json.Unmarshal(sealed, &g) != nil { // its error could quote a part of the entry
		return errUnreadable
	}
	o.Fill(func(req *Request) { g.into(req, o.ID) })
	k.filled.Store(true)
	return nil
}

// OpenKeptKeys puts the keys that the store keeps for the deployment of req into
// req, for a process that does not follow the deployment (KeptKeys does).
// ErrNoKeptKeys when it holds none; on an error req is as it was.
func OpenKeptKeys(ctx context.Context, req *Request) error {
	ctx, cancel := context.WithTimeout(ctx, keptKeysBounds.Load().Call)
	defer cancel()
	sealed, err := theKeyVault().Open(ctx, req.DeploymentID)
	if err != nil {
		return err
	}
	var g givenKeys
	if json.Unmarshal(sealed, &g) != nil { // its error could quote a part of the entry
		return errUnreadable
	}
	g.into(req, req.DeploymentID)
	return nil
}

// OpenAtStart is Open at the start of the process, where the store may come up
// after it: tried again until the bound Start, and only while the deployment
// keeps the status it has now.
func (k *KeptKeys) OpenAtStart(o KeyOwner) error {
	b := *keptKeysBounds.Load()
	was, _, _ := o.State()
	end := time.Now().Add(b.Start)
	for wait := b.First; ; wait = min(2*wait, time.Minute) {
		err := k.Open(o)
		if err == nil || errors.Is(err, ErrNoKeptKeys) || !time.Now().Add(wait).Before(end) {
			return err
		}
		o.Log.Warn("kept keys: the secret store does not give them yet", "id", o.ID, "err", err)
		time.Sleep(wait)
		if now, _, held := o.State(); !held || now != was {
			return err
		}
	}
}

// Settle removes the entry once the work it was kept for has ended, takes the
// mark away and saves the record. It is called after every save of the record
// and at the start of the process, and calls itself again when the time of a
// failed deployment ends or a removal was not confirmed.
func (k *KeptKeys) Settle(o KeyOwner) {
	if !k.marked.Load() {
		return
	}
	k.work.Lock()
	defer k.work.Unlock()
	status, ended, held := o.State()
	if !held || !k.marked.Load() {
		return
	}
	b := *keptKeysBounds.Load()
	due, over := keysDue(status, ended, b.Failed)
	if !over {
		return
	}
	if k.ending || k.again.After(due) {
		due = k.again
	}
	if wait := time.Until(due); wait > 0 {
		k.later(o, wait)
		return
	}
	if k.remove(o) != nil {
		k.again = time.Now().Add(b.Again)
		k.later(o, b.Again)
		return
	}
	k.marked.Store(false)
	k.filled.Store(false)
	if err := o.Save(); err != nil {
		o.Log.Warn("kept keys: the record keeps a mark of an entry that is not there", "id", o.ID, "err", err)
	}
}

// End removes the entry now, before the record itself goes. On an error the
// entry may stand and the record, which names it, has to stay; the removal is
// then tried again by itself.
func (k *KeptKeys) End(o KeyOwner) error {
	return k.EndIf(o, func() bool { return true })
}

// EndIf is End for a caller that judged the deployment some time before: it
// ends nothing, with ErrKeysInUse, once stands is false. stands is asked under
// the lock that Seal takes, and a retry or a wipe changes the state before it
// seals: either stands sees it, or its entry is written after this removal.
func (k *KeptKeys) EndIf(o KeyOwner, stands func() bool) error {
	k.work.Lock()
	defer k.work.Unlock()
	if !k.marked.Load() {
		return nil
	}
	if !stands() {
		return ErrKeysInUse
	}
	if k.remove(o) != nil {
		b := *keptKeysBounds.Load()
		k.ending, k.again = true, time.Now().Add(b.Again)
		k.later(o, b.Again)
		return errKeysStay
	}
	k.marked.Store(false)
	k.filled.Store(false)
	return nil
}

// keysDue is when the entry of a deployment in status goes; false while its
// work goes on, also for a status this version does not know.
func keysDue(status string, ended time.Time, failed time.Duration) (time.Time, bool) {
	switch status {
	case "ready", "adopted", "released", "wiped":
		return ended, true
	case "failed", "partial-failure":
		return ended.Add(failed), true
	}
	return time.Time{}, false
}

func (k *KeptKeys) remove(o KeyOwner) error {
	ctx, cancel := callBound()
	defer cancel()
	err := theKeyVault().Remove(ctx, o.ID)
	if err != nil {
		o.Log.Warn("kept keys: their removal is not confirmed", "id", o.ID, "err", err)
	}
	return err
}

func (k *KeptKeys) later(o KeyOwner, wait time.Duration) {
	if k.timer != nil {
		k.timer.Stop()
	}
	k.timer = time.AfterFunc(wait, func() { k.Settle(o) })
}
