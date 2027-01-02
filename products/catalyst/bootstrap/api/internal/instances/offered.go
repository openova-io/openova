package instances

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/typedparams"
)

// CodeNotBuilt is the error code of a create of an Application whose images no
// build publishes yet.
const CodeNotBuilt = "blueprint-not-built"

// OfferRefusal returns the refusal of a create of an Application of blueprint
// because of what its card offers, or nil when the create may go on:
//
//   - its images are not built: nobody installs it, a sovereign-admin neither,
//     because it would never run (409 blueprint-not-built);
//   - it is not listed: only a sovereign-admin installs it, on purpose
//     (403 blueprint-not-offered).
//
// visibility and notBuilt are what the catalog answered. An empty visibility
// means that it said nothing of the card (no catalog yet, or an object without
// the field): then the catalogue inside this program is asked. A Blueprint that
// neither knows is not refused here; the create looks for its object next.
func OfferRefusal(blueprint, visibility string, notBuilt, sovereignAdmin bool) *Refusal {
	if visibility == "" {
		if card, ok := catalog.BlueprintByID("bp-" + strings.TrimPrefix(blueprint, "bp-")); ok {
			visibility, notBuilt = string(card.Visibility), notBuilt || card.NotBuilt()
		}
	}
	switch {
	case notBuilt:
		return &Refusal{Status: http.StatusConflict, Code: CodeNotBuilt,
			Message: fmt.Sprintf("the Blueprint %s cannot be installed yet: the images it runs are not built; nothing was created", blueprint)}
	case visibility != "" && !sovereignAdmin:
		if msg := (typedparams.Blueprint{Visibility: visibility}).NotOffered(blueprint); msg != "" {
			return &Refusal{Status: http.StatusForbidden, Code: typedparams.CodeNotOffered, Message: msg}
		}
	}
	return nil
}

// NotBuilt reports whether a Blueprint document says that no build publishes
// its images.
func NotBuilt(document map[string]interface{}) bool {
	metadata, _ := document["metadata"].(map[string]interface{})
	annotations, _ := metadata["annotations"].(map[string]interface{})
	return annotations[catalog.ImageStateAnnotation] == catalog.ImageStateNotBuilt
}

// OfferFinal reports whether code refuses an Application for what its card
// says: no repeat of the same request changes that, so nothing waits for it.
func OfferFinal(code string) bool {
	return code == CodeNotBuilt || code == typedparams.CodeNotOffered
}
