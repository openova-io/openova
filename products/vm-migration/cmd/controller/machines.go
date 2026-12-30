package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/plan"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	listStep = "list-machines"
	// listDeadline bounds one list-machines Job, in seconds.
	listDeadline = 120
	// listBucket is how long one listing answers the same question: a Job of
	// the same provider, text and limit is reused within it.
	listBucket = 5 * time.Minute
	// listPolls and listPoll bound how long a request waits for its Job.
	listPolls = 25
	listPoll  = time.Second
	// maxListLimit is the most machines one request asks for.
	maxListLimit = 500
	// maxNameText is the longest text a machine name is searched for.
	maxNameText = 80
	// endedMessage answers a request that ended before the source answered.
	endedMessage = "the request ended before the source answered"
)

// machinesHandler lists the machines of a source provider through a
// list-machines helper Job, which signs in with the provider's login. The
// Job is owned by no object; it is removed an hour after it finishes.
type machinesHandler struct {
	Client client.Reader
	Asker  plan.Asker
	Log    *slog.Logger
	Now    func() time.Time
	// Sleep waits d, or returns the error of ctx when it ends first.
	Sleep func(ctx context.Context, d time.Duration) error
}

type machinesBody struct {
	Machines []json.RawMessage `json:"machines"`
}

// listData is the data of a list-machines result.
type listData struct {
	Machines *int `json:"machines"`
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (h machinesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	text := r.URL.Query().Get("name")
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxListLimit {
			writeMessage(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be 1 to %d", maxListLimit))
			return
		}
		limit = n
	}
	if len(text) > maxNameText {
		writeMessage(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("name is longer than %d bytes", maxNameText))
		return
	}
	sp := &migrationv1alpha1.SourceProvider{}
	err := h.Client.Get(ctx, client.ObjectKey{Namespace: h.Asker.Config.Namespace, Name: r.PathValue("name")}, sp)
	if apierrors.IsNotFound(err) {
		writeError(w, http.StatusNotFound, "provider-not-found")
		return
	}
	if err != nil && ctx.Err() != nil {
		writeMessage(w, http.StatusGatewayTimeout, "source-timeout", endedMessage)
		return
	}
	if err != nil {
		h.Log.Error("reading the source provider", "provider", r.PathValue("name"), "error", err)
		writeError(w, http.StatusInternalServerError, "internal-error")
		return
	}
	if why := plan.NotReady(sp); why != "" {
		writeMessage(w, http.StatusConflict, "provider-not-ready", why)
		return
	}
	if sp.Spec.Type != migrationv1alpha1.SourceProviderTypeVSphere {
		writeMessage(w, http.StatusConflict, "provider-not-listable",
			fmt.Sprintf("provider %s is of type %s, whose machines are not listed", sp.Name, sp.Spec.Type))
		return
	}
	// The Job answers one question: of this provider as it is now, for this
	// text and limit, within this bucket of time.
	key := fmt.Sprintf("%s %s %d %q %d %d", listStep, sp.UID, sp.Generation, text, limit, h.Now().Truncate(listBucket).Unix())
	args := []string{listStep, "--provider-url", sp.Spec.URL, "--thumbprint", sp.Spec.Thumbprint, "--name", text, "--limit", strconv.Itoa(limit)}
	for polls := 1; ; polls++ {
		ans, reason, message, err := h.Asker.Ask(ctx, nil, sp, key, listStep, listDeadline, args)
		switch {
		case err != nil && ctx.Err() != nil:
			// The request ended while its Job was read: the wait is over, not broken.
			writeMessage(w, http.StatusGatewayTimeout, "source-timeout", endedMessage)
			return
		case err != nil:
			h.Log.Error("listing machines", "provider", sp.Name, "error", err)
			writeError(w, http.StatusInternalServerError, "internal-error")
			return
		case ans != nil:
			h.answer(w, sp.Name, ans)
			return
		case reason == plan.ReasonSourceUnreadable:
			writeMessage(w, http.StatusServiceUnavailable, "source-unreachable", message)
			return
		case polls >= listPolls:
			writeMessage(w, http.StatusGatewayTimeout, "source-timeout", message)
			return
		}
		if err := h.Sleep(ctx, listPoll); err != nil {
			writeMessage(w, http.StatusGatewayTimeout, "source-timeout", message)
			return
		}
	}
}

// answer writes the machines of the answer line, which must be as many as
// the result counted.
func (h machinesHandler) answer(w http.ResponseWriter, provider string, ans *plan.Answer) {
	body := machinesBody{}
	data := listData{}
	err := json.Unmarshal(ans.Data, &data)
	if err == nil && data.Machines == nil {
		err = fmt.Errorf("the result counts no machines")
	}
	if err == nil {
		err = validate.DecodeLine(ans.Log, &body.Machines)
	}
	if err == nil && len(body.Machines) != *data.Machines {
		err = fmt.Errorf("the answer line holds %d machines, the result counts %d", len(body.Machines), *data.Machines)
	}
	if err != nil {
		h.Log.Error("reading the machines", "provider", provider, "error", err)
		writeMessage(w, http.StatusServiceUnavailable, "source-unreachable", "the list-machines Job answered: "+err.Error())
		return
	}
	if body.Machines == nil {
		body.Machines = []json.RawMessage{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
