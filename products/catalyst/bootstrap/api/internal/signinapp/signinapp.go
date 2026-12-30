// Package signinapp names the application a person goes on to after the sign-in
// page, by the name of its registered sign-in client.
//
// An application sends the person to the realm, and the realm sends them on to
// this server's own sign-in page. What reaches the page of the application they
// opened is the realm's state value only: three or four parts joined by dots, of
// which the third is the id the realm gave the client of the application when it
// was registered (the 16 bytes of a UUID in base64url without padding).
//
// The name is never taken from the address: whoever writes a link writes the
// address. The id is looked up in the realm, and what the realm does not know
// has no name.
package signinapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
)

const (
	// lookupTimeout is short: the page is complete without the name.
	lookupTimeout = 3 * time.Second
	// maxLookups bounds what this route, which needs no session, can ask of the
	// realm at one time. A request beyond it gets no name.
	maxLookups = 8
	// maxName is the longest name shown, in characters.
	maxName = 48
)

// lookup returns the registered client with this id.
type lookup func(ctx context.Context, id string) (keycloak.OIDCClient, error)

// Handler answers GET /api/v1/auth/application?state=<state> with
// {"name": "<name>"}. The person has no session yet, so the route needs none. Its
// answer is always 200, and the name is empty for a state it cannot read, an
// unknown or disabled client, a client without a plain name and a realm that does not
// answer: a reader cannot tell these apart, and learns a name only with the
// random id of its client.
type Handler struct {
	find  lookup
	slots chan struct{}
}

// New returns the handler that asks the Sovereign's realm.
func New() *Handler { return newHandler(findInRealm) }

func newHandler(find lookup) *Handler {
	return &Handler{find: find, slots: make(chan struct{}, maxLookups)}
}

// HandleName serves the route.
func (h *Handler) HandleName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// A failed write means the page is gone: there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(map[string]string{"name": h.name(r.Context(), r.URL.Query().Get("state"))})
}

func (h *Handler) name(ctx context.Context, state string) string {
	id, ok := clientID(state)
	if !ok {
		return ""
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	client, err := h.find(ctx, id)
	if err != nil {
		if !errors.Is(err, keycloak.ErrClientNotFound) && !errors.Is(err, context.Canceled) {
			slog.Warn("sign-in page: the application is not named", "err", err)
		}
		return ""
	}
	name := strings.TrimSpace(client.Name)
	if !client.Enabled || !plain(name) {
		return ""
	}
	return name
}

// plain says whether a registered name may stand on the sign-in page. An
// Organization registers clients of its own, so the text is not ours: a sentence,
// an address or a control character is no name of an application. "${...}", a
// message key of the realm's own clients, is none either.
func plain(name string) bool {
	return utf8.RuneCountInString(name) <= maxName && !strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" -.()&'+", r)
	})
}

// clientID reads the id of the client out of the realm's state value.
func clientID(state string) (string, bool) {
	parts := strings.SplitN(state, ".", 4)
	if len(parts) < 3 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	id, err := uuid.FromBytes(raw)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// findInRealm asks the realm with the server's own client. The secret is read
// for each call, so a rotated one is used at once.
func findInRealm(ctx context.Context, id string) (keycloak.OIDCClient, error) {
	secret, err := secretfile.ServerClientSecret()
	if err != nil {
		return keycloak.OIDCClient{}, err
	}
	return keycloak.New(
		env("CATALYST_KC_ADDR", "http://keycloak.keycloak.svc.cluster.local:8080"),
		env("CATALYST_KC_REALM", "sovereign"),
		env("CATALYST_KC_SA_CLIENT_ID", "catalyst-api-server"),
		secret,
	).GetClient(ctx, id)
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
