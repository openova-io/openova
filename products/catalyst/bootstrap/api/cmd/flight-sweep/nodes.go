package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// nodes prints "<region id>=<machines>,..." of the regions of the body, in
// their order. Each region is counted by the adapter of its own cloud, which
// states what its module builds (providers.NodeCounter). The code of a region
// is its code, else its cloudRegion. A region without a control-plane size is
// not measured where the count depends on that size: the create fills the size
// in or refuses the request, so the count without it is wrong.
func nodes(path string, stdout io.Writer, get func(string) (providers.CloudProvider, error), fail func(int, string, ...any) int) int {
	data, err := readFile(path)
	if err != nil {
		return fail(2, "%v", err)
	}
	var body struct {
		Regions []struct {
			Provider         string `json:"provider"`
			Code             string `json:"code"`
			CloudRegion      string `json:"cloudRegion"`
			ControlPlaneSize string `json:"controlPlaneSize"`
			WorkerCount      int    `json:"workerCount"`
		} `json:"regions"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return fail(2, "%s is not a request body: %v", path, err)
	}
	if len(body.Regions) == 0 {
		return fail(3, "not measured: the body names no region")
	}
	pairs := make([]string, 0, len(body.Regions))
	for i, r := range body.Regions {
		p, err := get(r.Provider)
		if err != nil {
			return fail(3, "not measured: region %d: %v", i+1, err)
		}
		counter, ok := p.(providers.NodeCounter)
		if !ok {
			return fail(3, "not measured: region %d: provider %q states no machine count", i+1, r.Provider)
		}
		code := r.Code
		if code == "" {
			code = r.CloudRegion
		}
		if code == "" {
			return fail(3, "not measured: region %d has no code", i+1)
		}
		id, n := counter.RegionNodes(code, r.ControlPlaneSize, r.WorkerCount)
		if r.ControlPlaneSize == "" {
			if _, sized := counter.RegionNodes(code, "any", r.WorkerCount); sized != n {
				return fail(3, "not measured: region %d has no control-plane size, and provider %q builds the control plane by it", i+1, r.Provider)
			}
		}
		pairs = append(pairs, fmt.Sprintf("%s=%d", id, n))
	}
	_, _ = fmt.Fprintln(stdout, strings.Join(pairs, ","))
	return 0
}
