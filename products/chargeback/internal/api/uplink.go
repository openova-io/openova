package api

// BSS-302 — the child's side of the instance link: where this instance
// reports its usage (the uplink settings) and a day reported now. The
// statements themselves leave through the commercial outbox, delivered by
// federation.Uplink.

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// uplinkView is the uplink as the settings screen shows it: the link secret
// is never answered, only whether one is stored.
type uplinkView struct {
	Mode       string            `json:"mode"`
	URL        string            `json:"url"`
	SecretSet  bool              `json:"secret_set"`
	InstanceID string            `json:"instance_id"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Days       []store.UplinkDay `json:"days"`
}

// uplinkBody is PUT /api/v1/billing-settings/uplink. An empty secret keeps
// the one stored.
type uplinkBody struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

// uplinkRunBody is POST /api/v1/billing-settings/uplink/run; an empty day is
// yesterday.
type uplinkRunBody struct {
	Day string `json:"day"`
}

func (h *Handler) uplinkView(r *http.Request, u store.Uplink) (uplinkView, error) {
	ctx := r.Context()
	id, err := h.Store.InstanceID(ctx)
	if err != nil {
		return uplinkView{}, err
	}
	days, err := h.Store.ListUplinkDays(ctx, 40)
	if err != nil {
		return uplinkView{}, err
	}
	return uplinkView{Mode: u.Mode, URL: u.URL, SecretSet: len(u.SecretEnc) > 0, InstanceID: id, UpdatedAt: u.UpdatedAt, Days: days}, nil
}

func (h *Handler) getUplink(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.MeteringRead); !ok {
		return
	}
	u, err := h.Store.GetUplink(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	v, err := h.uplinkView(r, u)
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *Handler) putUplink(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.SettingsManage); !ok {
		return
	}
	var in uplinkBody
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	var sealed []byte
	if in.Secret != "" {
		if strings.TrimSpace(in.Secret) != in.Secret || len(in.Secret) > 256 {
			writeErr(w, http.StatusBadRequest, "secret must be the link secret the parent issued, as it was given")
			return
		}
		if h.Keys == nil {
			writeErr(w, http.StatusServiceUnavailable, "no key is configured to keep the link secret")
			return
		}
		var err error
		if sealed, err = h.Keys.Seal([]byte(in.Secret)); err != nil {
			slog.Error("uplink: seal the link secret", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	u, err := h.Store.SetUplink(r.Context(), in.Mode, in.URL, sealed)
	if err != nil {
		storeErr(w, err)
		return
	}
	// The secret is never written to the audit, only that it changed.
	h.audit(r, nil, "billing.settings.uplink", map[string]any{"mode": u.Mode, "url": u.URL, "secret_changed": sealed != nil})
	v, err := h.uplinkView(r, u)
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// runUplink builds the statement of one day now and queues it when its lines
// changed, without waiting for the daily build.
func (h *Handler) runUplink(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.SettingsManage); !ok {
		return
	}
	if h.Uplink == nil {
		writeErr(w, http.StatusServiceUnavailable, "the uplink is not running on this instance")
		return
	}
	var in uplinkRunBody
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	today := h.Now().UTC().Truncate(24 * time.Hour)
	day := today.Add(-24 * time.Hour)
	if in.Day != "" {
		d, err := time.Parse(time.DateOnly, in.Day)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "day must be a date, YYYY-MM-DD")
			return
		}
		if d.After(today) {
			writeErr(w, http.StatusBadRequest, "day must not be after today, "+today.Format(time.DateOnly))
			return
		}
		day = d
	}
	q, err := h.Uplink.Queue(r.Context(), day)
	switch {
	case errors.Is(err, federation.ErrOff):
		writeErr(w, http.StatusConflict, "this instance reports its usage to no parent; set the uplink to push first")
		return
	case errors.Is(err, store.ErrInvalid), errors.Is(err, federation.ErrInvalid):
		// The day's usage cannot be stated (a total below zero, a SKU in two
		// units): the request was right, the data is not.
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	case err != nil:
		storeErr(w, err)
		return
	}
	if q.Queued {
		h.audit(r, nil, "billing.uplink.run", map[string]any{"day": day.Format(time.DateOnly), "revision": q.Revision})
	}
	writeJSON(w, http.StatusOK, map[string]any{"day": day.Format(time.DateOnly), "revision": q.Revision, "queued": q.Queued})
}
