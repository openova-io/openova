package huawei

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
)

// wholeList reads the list of one kind of leftoverListings to its end and
// returns its items as T. Every list by which a wipe finds what it deletes, and
// by which it says that nothing stands, comes from here, and it fails closed as
// listItems does: any status but 200 is an error, a 404 as well. A 404 for one
// object that was just deleted says that it is gone; a 404 for a list says only
// that nothing was read. So is a list the answer counts longer than it is, and
// one that cannot be read to its last page.
func wholeList[T any](ctx context.Context, client *http.Client, hw hwCreds, region, kind string) ([]T, error) {
	hw.Region = region
	items, _, err := listItems(ctx, client, hw, listingOf(kind))
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", kind, err)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", kind, err)
	}
	var out []T
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("list %s: decode: %w", kind, err)
	}
	return out, nil
}

// listingOf is the entry of leftoverListings for kind. A kind without one is a
// fault of the program.
func listingOf(kind string) leftoverListing {
	at := slices.IndexFunc(leftoverListings, func(l leftoverListing) bool { return l.kind == kind })
	if at < 0 {
		panic("huawei: no listing of " + kind)
	}
	return leftoverListings[at]
}
