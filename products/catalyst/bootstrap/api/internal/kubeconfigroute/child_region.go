package kubeconfigroute

import (
	"context"
	"net/http"
)

type childRegionKey struct{}

// AsChildRegion marks a request as the call of a region of a child. Only the
// route sets it, on a Sovereign that is itself a parent and so has two callers
// on one route; the mark lives in the context, never in what a caller sends.
func AsChildRegion(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), childRegionKey{}, true))
}

// FromChildRegion says whether the route marked the request. Such a caller has
// proved nothing yet: the handler compares its token with the record's.
func FromChildRegion(r *http.Request) bool {
	marked, _ := r.Context().Value(childRegionKey{}).(bool)
	return marked
}
