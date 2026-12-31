// Package signinapp names the application a person goes on to after the sign-in
// page, by the name of its registered sign-in client, and gives the address of
// that application's public page for the way back, where its registration names one.
//
// An application sends the person to the realm, and the realm sends them on to
// this server's own sign-in page. What reaches the page of the application they
// opened is the realm's state value only: three or four parts joined by dots, of
// which the third is the id the realm gave the client of the application when it
// was registered (the 16 bytes of a UUID in base64url without padding).
//
// Whoever writes a link to the sign-in page writes its state value, and so chooses
// which registered client is asked for, but not what is registered for it: name and
// address are those of the realm, and what the realm does not know has neither.
// Because the choice is free, a registration counts for the way back only when the
// platform made it (ownerMark), when it names a public page (publicPage), and when
// that page lies below the Sovereign's own domain.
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
	// realm at one time. A request beyond it gets an empty answer.
	maxLookups = 8
	// maxName is the longest name shown, in characters.
	maxName = 48
	// ownerMark is the attribute the sign-in bridge puts on every client that is
	// registered from a namespace, with that namespace as its value. The bridge
	// removes it from what is submitted and sets it itself, so an Organization can
	// neither leave it out nor choose it. A client of the platform's own realm and
	// releases has none. The namespaces of the platform that register this way put
	// a sign-in in front of its consoles and have no page without a session, so a
	// marked client never has a way back and no list of namespaces is needed.
	ownerMark = "bp-sso-bridge.owner-namespace"
	// publicPage is the attribute with which the platform's own registration of an
	// application names a page of it that everybody can read. Most applications
	// have none: their start page begins the sign-in again, and a link to it leads
	// a person back to where they are. The bridge removes every attribute with
	// this prefix from what a namespace submits, so no Organization can name one.
	publicPage = "bp-sso-bridge.public-page"
)

// lookup returns the registered client with this id.
type lookup func(ctx context.Context, id string) (keycloak.OIDCClient, error)

// Handler answers GET /api/v1/auth/application?state=<state> with
// {"name": "<name>", "address": "<address>"}. The person has no session yet, so
// the route needs none. Its answer is always 200, and both are empty for a state
// it cannot read, an unknown or disabled client and a realm that does not answer:
// a reader cannot tell these apart, and learns something only with the random id
// of a client. The name alone is empty for a client without a plain name, the
// address alone for one that a namespace registered or that names no public page
// on its one registered host.
type Handler struct {
	find  lookup
	slots chan struct{}
}

// New returns the handler that asks the Sovereign's realm.
func New() *Handler { return newHandler(findInRealm) }

func newHandler(find lookup) *Handler {
	return &Handler{find: find, slots: make(chan struct{}, maxLookups)}
}

// application is the answer of the route.
type application struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// HandleName serves the route.
func (h *Handler) HandleName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// A failed write means the page is gone: there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(h.application(r.Context(), r.URL.Query().Get("state")))
}

func (h *Handler) application(ctx context.Context, state string) application {
	id, ok := clientID(state)
	if !ok {
		return application{}
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return application{}
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	client, err := h.find(ctx, id)
	if err != nil {
		if !errors.Is(err, keycloak.ErrClientNotFound) && !errors.Is(err, context.Canceled) {
			slog.Warn("sign-in page: the application is not named", "err", err)
		}
		return application{}
	}
	if !client.Enabled {
		return application{}
	}
	name := strings.TrimSpace(client.Name)
	if !plain(name) {
		name = ""
	}
	if _, marked := client.Attributes[ownerMark]; marked {
		return application{Name: name}
	}
	return application{Name: name, Address: address(client.Attributes[publicPage], client.RedirectURIs, os.Getenv("SOVEREIGN_FQDN"))}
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
