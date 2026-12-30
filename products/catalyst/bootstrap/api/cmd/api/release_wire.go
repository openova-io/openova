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
// a candidate. CATALYST_GHCR_PULL_TOKEN is the pull login this parent holds
// for that registry; without it the release is read without a login.
func init() {
	provisioner.Releases = releaseSource()
}

// releaseSource is the release source of this process, read from its
// environment when it is called (the tests set both variables before they call
// it).
func releaseSource() *provisioner.ReleaseSource {
	return provisioner.NewReleaseSource(os.Getenv("CATALYST_RELEASE_CANDIDATES"), os.Getenv("CATALYST_GHCR_PULL_TOKEN"), provisioner.RunningRelease(mustHomeCoreClient(slog.Default())))
}
