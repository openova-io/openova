package endedsessions

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

// AddressEnv names the environment variable with the store's host and port.
const AddressEnv = "CATALYST_SESSION_STORE_ADDR"

const (
	// callLimit bounds one question to the store: a request waits at most
	// this long before it is refused.
	callLimit = time.Second
	// dialPause is how long a failed first connection is remembered, so that
	// requests are refused at once instead of each one dialling in turn.
	dialPause = time.Second
)

// FromEnvironment returns the record of this installation.
//
//   - AddressEnv set: the record in that Valkey. The connection is made at the
//     first question, so the API starts, and answers its health and sign-in
//     routes, while the store is down.
//   - Not set on a Sovereign (SOVEREIGN_FQDN is set): a record that is never
//     reachable. A Sovereign without its store refuses sessions; it does not
//     quietly accept the ended ones.
//   - Not set elsewhere (the parent installation, a local run): nil, no
//     record. A sign-out there ends the browser's session only, and the log
//     says so.
func FromEnvironment(log *slog.Logger) *Record {
	addr := strings.TrimSpace(os.Getenv(AddressEnv))
	switch {
	case addr != "":
		log.Info("sessions: ended sessions are recorded in the shared store", "addr", addr)
		return New(&valkeyStore{addr: addr})
	case strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "":
		log.Error("sessions: no address of the session store on a Sovereign: every session is refused", "env", AddressEnv)
		return New(noStore{})
	default:
		log.Warn("sessions: no session store: a signed-out session stays valid until its expiry", "env", AddressEnv)
		return nil
	}
}

// noStore is the store of a Sovereign whose address is missing.
type noStore struct{}

var errNoAddress = errors.New("no address configured (" + AddressEnv + ")")

func (noStore) Read(context.Context, ...string) ([]string, error) { return nil, errNoAddress }

func (noStore) Write(context.Context, string, string, time.Duration) error { return errNoAddress }

// valkeyStore is the store in Valkey. The client dials when it is made, so it
// is made at the first use; after that it reconnects by itself.
type valkeyStore struct {
	addr string

	mu      sync.Mutex
	client  valkey.Client
	failure error
	retryAt time.Time
}

func (v *valkeyStore) connection() (valkey.Client, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.client != nil {
		return v.client, nil
	}
	if v.failure != nil && time.Now().Before(v.retryAt) {
		return nil, v.failure
	}
	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{v.addr},
		Dialer:            net.Dialer{Timeout: callLimit},
		ConnWriteTimeout:  callLimit,
		ForceSingleClient: true,
		// No copy of an answer in this process, and no second try: a
		// question that fails is answered with a refusal.
		DisableCache: true,
		DisableRetry: true,
	})
	if err != nil {
		v.failure, v.retryAt = err, time.Now().Add(dialPause)
		return nil, err
	}
	v.client, v.failure = client, nil
	return client, nil
}

func (v *valkeyStore) Read(ctx context.Context, keys ...string) ([]string, error) {
	client, err := v.connection()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	answers, err := client.Do(ctx, client.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, err
	}
	values := make([]string, len(answers))
	for i, answer := range answers {
		value, err := answer.ToString()
		if err != nil && !valkey.IsValkeyNil(err) {
			return nil, err
		}
		values[i] = value
	}
	return values, nil
}

func (v *valkeyStore) Write(ctx context.Context, key, value string, ttl time.Duration) error {
	client, err := v.connection()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return client.Do(ctx, client.B().Set().Key(key).Value(value).Px(ttl).Build()).Error()
}
