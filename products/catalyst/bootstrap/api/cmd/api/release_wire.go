package main

import (
	"log/slog"
	"os"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// SOV-510: the release a create installs is decided and checked by this
// source (provisioner.AdmitRelease, the last step of AdmitRequest): the
// registry and release repository the children read, the committed release
// key, and the release this parent runs, read from its own cluster.
// CATALYST_RELEASE_CANDIDATES names the candidates repository of the release
// train; set only on the parent of the gate environment, it lets a create name
// a candidate.
func init() {
	provisioner.Releases = provisioner.NewReleaseSource(os.Getenv("CATALYST_RELEASE_CANDIDATES"), provisioner.RunningRelease(mustHomeCoreClient(slog.Default())))
}
