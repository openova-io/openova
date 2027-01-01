package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/openova-io/openova/core/services/shared/orgapps"
)

// catalogNames are the ids and slugs a list of applications may name. The zero
// value judges only the size of the list: no catalog is configured.
type catalogNames struct {
	known  map[string]bool
	unread bool // the catalog did not answer
}

// readCatalogNames asks the catalog when the list names something.
func (h *Handler) readCatalogNames(ctx context.Context, apps []string) catalogNames {
	if h.Catalog == nil || len(apps) == 0 || len(apps) > orgapps.Max {
		return catalogNames{}
	}
	list, err := h.Catalog.ListApps(ctx)
	if err != nil {
		slog.Error("the applications of an Organization cannot be checked", "error", err)
		return catalogNames{unread: true}
	}
	known := make(map[string]bool, 2*len(list))
	for i := range list {
		known[list[i].ID], known[list[i].Slug] = true, true
	}
	return catalogNames{known: known}
}

// appsRefused refuses a list of applications, with the answer's status.
type appsRefused struct {
	status  int
	message string
}

func (e *appsRefused) Error() string { return e.message }

// refuse judges a list a person sends; nil when it can be taken. held are the
// applications the Organization has: it keeps them when the catalog does not
// hold them any more.
func (n catalogNames) refuse(apps, held []string) *appsRefused {
	if msg := orgapps.Check(apps); msg != "" {
		return &appsRefused{http.StatusUnprocessableEntity, msg}
	}
	for _, a := range apps {
		switch {
		case n.known[a] || slices.Contains(held, a):
		case n.unread:
			return &appsRefused{http.StatusBadGateway, "The applications cannot be checked right now. Please try again."}
		case n.known != nil:
			return &appsRefused{http.StatusUnprocessableEntity,
				fmt.Sprintf("The application %q is not in the catalog. Please choose your applications again.", a)}
		}
	}
	return nil
}
