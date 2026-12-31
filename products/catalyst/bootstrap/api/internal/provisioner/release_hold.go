package provisioner

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// knowsHold refuses a create that asks for a hold before the parent lets go
// (releaseAfterHours, ADR-0061) of a release whose kit does not take the hours:
// such a release refuses the key of its variables document only on the running
// installation, in the steps of the cutover that write the nodes' registry
// files. manifest is the verified manifest of the kit <repo>:<tag>, so each
// layer is held to the digest that the release key signed.
func (s *ReleaseSource) knowsHold(ctx context.Context, repo, tag string, manifest []byte) error {
	where := s.Host + "/" + repo + ":" + tag
	var m struct {
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return refuse(http.StatusBadGateway, "release-not-verified", "the manifest of the kit %s cannot be read: %v", where, err)
	}
	c := &registryClient{s: s, repo: repo}
	for _, l := range m.Layers {
		if !digestForm.MatchString(l.Digest) {
			return refuse(http.StatusBadGateway, "release-not-verified", "the kit %s names a layer without a digest", where)
		}
		status, blob, _, err := c.get(ctx, "blobs/"+l.Digest, false)
		if err == nil && status != http.StatusOK {
			err = fmt.Errorf("the registry answered %d", status)
		}
		if err == nil && digestOfBytes(blob) != l.Digest {
			err = fmt.Errorf("the registry sent other content than the digest names")
		}
		var files []byte
		if err == nil {
			var zr *gzip.Reader
			if zr, err = gzip.NewReader(bytes.NewReader(blob)); err == nil {
				files, err = io.ReadAll(io.LimitReader(zr, 64<<20))
			}
		}
		if err != nil {
			return refuse(http.StatusBadGateway, "release-not-verified", "the content of the kit %s cannot be read: %v", where, err)
		}
		// The kit's files lie uncompressed in the archive; the one that hands
		// the hours to the engine names the variable.
		if bytes.Contains(files, []byte("${"+upstream.ParentReleaseAfterHoursKey)) {
			return nil
		}
	}
	r := refuse(http.StatusBadRequest, "release-knows-no-hold", "the release %s does not know releaseAfterHours: its cutover would stop at the unknown key; leave the field out, or name a release that holds it", tag)
	r.Field = "releaseAfterHours"
	return r
}
