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
//   - DirectoryEnv set (the parent installation): the record in that directory.
//   - Neither on a Sovereign (SOVEREIGN_FQDN is set): a record that is never
//     reachable. A Sovereign without its store refuses sessions; it does not
//     quietly accept the ended ones.
//   - Neither elsewhere (a local run): nil, no record. A sign-out there ends
//     the browser's session only, and the log says so.
func FromEnvironment(log *slog.Logger) *Record {
	addr := strings.TrimSpace(os.Getenv(AddressEnv))
	dir := strings.TrimSpace(os.Getenv(DirectoryEnv))
	switch {
	case addr != "":
		log.Info("sessions: ended sessions are recorded in the shared store", "addr", addr)
		return New(&valkeyStore{addr: addr})
	case dir != "":
		// A directory that cannot be made is met again by every question,
		// which then refuses the session.
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Error("sessions: the directory of the ended sessions cannot be made: every session is refused", "err", err)
		}
		log.Info("sessions: ended sessions are recorded on the volume of this installation", "dir", dir)
		return New(Directory(dir))
	case strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "":
		log.Error("sessions: no address of the session store on a Sovereign: every session is refused", "env", AddressEnv)
		return New(noStore{})
	default:
		log.Warn("sessions: no session store: a signed-out session stays valid until its expiry", "env", AddressEnv)
		return nil
	}
}

// ServiceAddressEnv names the store's host and port for the Organization
// services; VALKEY_USERNAME and VALKEY_PASSWORD go with it.
const ServiceAddressEnv = "VALKEY_ADDR"

// ForServices returns the record as the Organization services reach it. They
// run only where the store runs, so a missing address is a fault: the service
// starts and refuses every session.
func ForServices(log *slog.Logger) *Record {
	addr := strings.TrimSpace(os.Getenv(ServiceAddressEnv))
	if addr == "" {
		log.Error("sessions: no address of the session store: every session is refused", "env", ServiceAddressEnv)
		return New(noStore{})
	}
	return New(&valkeyStore{
		addr:     addr,
		username: os.Getenv("VALKEY_USERNAME"),
		password: os.Getenv("VALKEY_PASSWORD"),
	})
}

// noStore is the store of an installation whose address is missing.
type noStore struct{}

var errNoAddress = errors.New("no address of the session store configured")

func (noStore) Read(context.Context, ...string) ([]string, error) { return nil, errNoAddress }

func (noStore) Write(context.Context, string, string, time.Duration) error { return errNoAddress }

// valkeyStore is the store in Valkey. The client dials when it is made, so it
// is made at the first use; after that it reconnects by itself.
type valkeyStore struct {
	addr               string
	username, password string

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
		Username:          v.username,
		Password:          v.password,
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
