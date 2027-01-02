package huawei

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// cloudFlavor is one machine type as the cloud lists it for the project.
type cloudFlavor struct {
	Name  string `json:"name"`
	VCPUs string `json:"vcpus"`
	RAM   int    `json:"ram"` // MiB
	Specs struct {
		Status string `json:"cond:operation:status"`
		Zones  string `json:"cond:operation:az"` // "zone(state),zone(state)"
	} `json:"os_extra_specs"`
}

// listFlavors reads the machine types the cloud offers the project.
func listFlavors(ctx context.Context, client *http.Client, hw hwCreds) ([]cloudFlavor, error) {
	var answer struct {
		Flavors *[]cloudFlavor `json:"flavors"`
	}
	if err := askCloud(ctx, client, hw, "ecs", "/v1/{p}/cloudservers/flavors", &answer); err != nil {
		return nil, err
	}
	if answer.Flavors == nil {
		return nil, fmt.Errorf("the cloud's answer holds no list of machine types")
	}
	return *answer.Flavors, nil
}

// sizesOf gives the listed types as flavors of a cloud profile. One whose
// numbers do not read is left out, so its size stays unknown.
func sizesOf(listed []cloudFlavor) []cloudprofile.Flavor {
	var out []cloudprofile.Flavor
	for _, f := range listed {
		n, err := strconv.Atoi(strings.TrimSpace(f.VCPUs))
		if err != nil || n <= 0 || f.RAM <= 0 {
			continue
		}
		out = append(out, cloudprofile.Flavor{Name: f.Name, VCPU: n, MemoryGiB: float64(f.RAM) / 1024})
	}
	return out
}
