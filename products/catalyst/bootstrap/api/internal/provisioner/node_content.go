// The pinned node content the parent passes to every module.
//
// The build of the node content (.github/workflows/build-node-content.yaml)
// records the digest of the content it published and the content version it
// built (the contentVersion of infra/node-content/manifest.yaml) as two values
// of the parent's chart; the release cut applies them; the chart gives them to
// the API as the two environment variables below; New() reads them once and
// Provision() writes them into the variables of every deployment as the module
// inputs node_content_digest and node_content_version. A module that boots its
// control plane from the machine image of that content looks the image up by
// the digest; every other module accepts the pair and ignores it. Both unset
// leaves both inputs empty.
package provisioner

import (
	"os"
	"strings"
)

// The environment variables of the pinned node content.
const (
	EnvNodeContentDigest  = "CATALYST_NODE_CONTENT_DIGEST"
	EnvNodeContentVersion = "CATALYST_NODE_CONTENT_VERSION"
)

// NodeContent is the pinned node content: the digest of the content and its
// content version. Both are empty when the parent's chart pins none.
type NodeContent struct {
	Digest  string
	Version string
}

// nodeContentFromEnv reads the pinned node content from the environment.
func nodeContentFromEnv() NodeContent {
	return NodeContent{
		Digest:  strings.TrimSpace(os.Getenv(EnvNodeContentDigest)),
		Version: strings.TrimSpace(os.Getenv(EnvNodeContentVersion)),
	}
}

// stampNodeContent gives req the parent's pinned node content when the
// request carries none of its own. The wizard never sets it (the fields are
// json:"-"), so the parent's settings are the only source.
func stampNodeContent(req *Request, pin NodeContent) {
	if req.NodeContentDigest == "" && req.NodeContentVersion == "" {
		req.NodeContentDigest = pin.Digest
		req.NodeContentVersion = pin.Version
	}
}
