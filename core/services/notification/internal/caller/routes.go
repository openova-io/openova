package caller

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/core/services/shared/respond"
)

// maxBody holds a full key set of the largest keys.
const maxBody = 128 << 10

// refusal is the body of an error answer, the same shape as every other
// answer of the service. It never repeats a value of the request.
type refusal struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Routes registers PUT and DELETE /v1/callers/{id} and PUT /v1/caller/keys on
// mux. The first two are for the configured administrators alone and are not
// published outside the cluster. The third is for a child, which can change
// its own keys and nobody else's: the id is the one its token proved.
func Routes(mux *http.ServeMux, a Authenticator, r Registry) {
	h := routes{callers: a, registry: r}
	mux.HandleFunc("PUT /v1/callers/{id}", h.put)
	mux.HandleFunc("DELETE /v1/callers/{id}", h.remove)
	mux.HandleFunc("PUT /v1/caller/keys", h.rotate)
}

type routes struct {
	callers  Authenticator
	registry Registry
}

func (h routes) put(w http.ResponseWriter, req *http.Request) {
	if _, ok := h.allow(w, req, func(c Caller) bool { return c.Admin }); !ok {
		return
	}
	var body Registration
	if !decode(w, req, &body) {
		return
	}
	done(w, req, h.registry.Put(req.Context(), req.PathValue("id"), body))
}

func (h routes) remove(w http.ResponseWriter, req *http.Request) {
	if _, ok := h.allow(w, req, func(c Caller) bool { return c.Admin }); !ok {
		return
	}
	done(w, req, h.registry.Delete(req.Context(), req.PathValue("id")))
}

func (h routes) rotate(w http.ResponseWriter, req *http.Request) {
	c, ok := h.allow(w, req, func(c Caller) bool { return c.Kind == Sovereign })
	if !ok {
		return
	}
	var body struct {
		Keys []Key `json:"keys"`
	}
	if !decode(w, req, &body) {
		return
	}
	done(w, req, h.registry.RotateKeys(req.Context(), c.ID, body.Keys))
}

// allow authenticates the call before a byte of its body is read.
func (h routes) allow(w http.ResponseWriter, req *http.Request, may func(Caller) bool) (Caller, bool) {
	scheme, token, _ := strings.Cut(req.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		answer(w, req, ErrUnauthenticated)
		return Caller{}, false
	}
	c, err := h.callers.Authenticate(req.Context(), strings.TrimSpace(token))
	if err == nil && !may(c) {
		err = ErrForbidden
	}
	if err != nil {
		answer(w, req, err)
		return Caller{}, false
	}
	return c, true
}

// decode refuses an unknown field: a misspelt "suspended" must not pass.
func decode(w http.ResponseWriter, req *http.Request, into any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBody))
	d.DisallowUnknownFields()
	if d.Decode(into) != nil || d.More() {
		answer(w, req, ErrInvalid)
		return false
	}
	return true
}

func done(w http.ResponseWriter, req *http.Request, err error) {
	if err != nil {
		answer(w, req, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func answer(w http.ResponseWriter, req *http.Request, err error) {
	switch {
	case errors.Is(err, ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", "Bearer")
		respond.JSON(w, http.StatusUnauthorized, refusal{"unauthenticated", "The token is missing, expired or not known here."})
	case errors.Is(err, ErrSuspended):
		respond.JSON(w, http.StatusForbidden, refusal{"caller-suspended", "This caller is suspended."})
	case errors.Is(err, ErrForbidden):
		respond.JSON(w, http.StatusForbidden, refusal{"forbidden", "This caller may not use this route."})
	case errors.Is(err, ErrNotFound):
		respond.JSON(w, http.StatusNotFound, refusal{"not-found", "No such caller."})
	case errors.Is(err, ErrKeyTaken):
		respond.JSON(w, http.StatusConflict, refusal{"key-taken", "A key of this set is registered for another caller."})
	case errors.Is(err, ErrInvalid):
		// The text of ErrInvalid names a field, never its value.
		respond.JSON(w, http.StatusUnprocessableEntity, refusal{"invalid-registration", err.Error()})
	default:
		slog.ErrorContext(req.Context(), "caller route failed", "method", req.Method, "error", err)
		w.Header().Set("Retry-After", "5")
		respond.JSON(w, http.StatusServiceUnavailable, refusal{"unavailable", "The service cannot answer now. Try again."})
	}
}
