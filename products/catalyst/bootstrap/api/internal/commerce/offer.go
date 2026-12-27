// Package commerce holds the routes of catalyst-api for the commerce
// offer of the Sovereign (BSS-102; docs/adr/0028-commerce-and-billing.md,
// decision B5). OfferRoute serves the committed offer to order capture and
// the storefront.
package commerce

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"

	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// OfferSource reads the carrier ConfigMap of the committed offer,
// catalyst-system/commerce-offer, of the cluster that applies the intent.
type OfferSource interface {
	// CommerceOffer returns the ConfigMap, nil when the cluster has none,
	// and false while the source has not synced. It may wait a short time
	// for the first sync, never longer than ctx.
	CommerceOffer(ctx context.Context) (*corev1.ConfigMap, bool)
}

// OfferRoute is the route GET /api/v1/commerce/offer. It needs no
// session: the offer is a public price list. Its answers:
//
//   - 200 with the key offer.json of the ConfigMap byte for byte, and the
//     headers ETag "<content_hash>", X-Offer-Version <version> and
//     Cache-Control no-cache. Without the ConfigMap it serves the embedded
//     default offer (version 0) the same way; it never answers 404.
//   - 304 with the same headers and no body when If-None-Match names the
//     content hash, or is "*".
//   - 503 {"error":"cache-not-synced"} when Source has not synced within its
//     short wait, or when there is no Source.
//   - 503 {"error":"offer-invalid"} when the ConfigMap's offer.json fails
//     offer.Parse: a reader must not price from it, and the default offer
//     is not what this Sovereign sells.
type OfferRoute struct {
	Source OfferSource
	Log    *slog.Logger // nil: nothing is logged

	mu  sync.Mutex
	key string          // uid and resourceVersion of the ConfigMap parsed last
	doc *offer.Document // its document, or nil when it failed offer.Parse
}

// ServeHTTP answers one request as the type's comment describes.
func (c *OfferRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c.Source == nil {
		offerRefuse(w, "cache-not-synced")
		return
	}
	cm, synced := c.Source.CommerceOffer(r.Context())
	if !synced {
		offerRefuse(w, "cache-not-synced")
		return
	}
	doc := offer.Default()
	if cm != nil {
		if doc = c.parse(cm); doc == nil {
			offerRefuse(w, "offer-invalid")
			return
		}
	}
	h := w.Header()
	h.Set("ETag", `"`+doc.ContentHash+`"`)
	h.Set("X-Offer-Version", strconv.FormatInt(doc.Version, 10))
	h.Set("Cache-Control", "no-cache")
	if offerETagMatches(r.Header.Get("If-None-Match"), doc.ContentHash) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc.Raw)
}

// parse returns the document of cm's offer.json, or nil when it fails
// offer.Parse. The result is kept for the uid and resourceVersion of cm, so
// a document is parsed once per change of the ConfigMap.
func (c *OfferRoute) parse(cm *corev1.ConfigMap) *offer.Document {
	key := string(cm.UID) + "/" + cm.ResourceVersion
	c.mu.Lock()
	defer c.mu.Unlock()
	if cm.ResourceVersion != "" && key == c.key {
		return c.doc
	}
	doc, err := offer.Parse([]byte(cm.Data[offer.DataKey]))
	if err != nil && c.Log != nil {
		c.Log.Error("commerce offer: the ConfigMap holds no valid offer; GET /api/v1/commerce/offer answers 503",
			"namespace", cm.Namespace, "name", cm.Name, "resourceVersion", cm.ResourceVersion, "err", err)
	}
	c.key, c.doc = key, doc
	return doc
}

// offerETagMatches reports whether an If-None-Match header names the entity
// tag of hash: "*", or a list of tags one of which, weak or strong, is
// "<hash>".
func offerETagMatches(header, hash string) bool {
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
		if tag == "*" || tag == `"`+hash+`"` {
			return true
		}
	}
	return false
}

// offerRefuse writes a 503 with the body {"error": code}.
func offerRefuse(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}
