package agentproject

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/services/shared/orgslug"
)

// imageParameter is the parameter of a staging that names the image it runs.
const imageParameter = "image"

var (
	imageSegment = regexp.MustCompile(`^[a-z0-9]+([._-]+[a-z0-9]+)*$`)
	imageTag     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	imageDigest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// imageRef is an image reference taken apart.
type imageRef struct {
	registry string   // the host, with its port when it names one
	path     []string // the segments of the repository
}

// parseImage takes ref apart: <registry>/<path>[:<tag>]@sha256:<digest>. Nothing
// is trimmed, lowered or completed: a reference that a container runtime would
// read with a registry or a tag of its own choice is not one here.
func parseImage(ref string) (imageRef, bool) {
	name, digest, ok := strings.Cut(ref, "@")
	if !ok || !imageDigest.MatchString(digest) {
		return imageRef{}, false
	}
	registry, repository, ok := strings.Cut(name, "/")
	if !ok || registry == "" {
		return imageRef{}, false
	}
	path := strings.Split(repository, "/")
	last := len(path) - 1
	if bare, tag, tagged := strings.Cut(path[last], ":"); tagged {
		if !imageTag.MatchString(tag) {
			return imageRef{}, false
		}
		path[last] = bare
	}
	for _, segment := range path {
		if !imageSegment.MatchString(segment) {
			return imageRef{}, false
		}
	}
	return imageRef{registry: registry, path: path}, true
}

// imageRefusal says why a staging of the Organization org may not run image;
// "" when it may. registry is the host of the Sovereign's own registry, from
// the installation's configuration and never from the request; "" is none, and
// then no image passes. The first segment of the path is the project of the
// registry, and it has to be the Organization's own: every other project, also
// one that serves images of another registry, holds what somebody else chose.
// An Organization from before the name was reserved can be called like a project
// of the platform: nothing there is its own, so no image passes for it.
// The admission policy organization-image-path says the same of the Pods.
func imageRefusal(image any, registry, org string) string {
	if registry == "" {
		return "this installation names no registry of its own, so an agent stages no image here"
	}
	if orgslug.RegistryProject(org) {
		return fmt.Sprintf("the project %q of the registry is the platform's own, so an agent of the Organization with that name stages no image", org)
	}
	want := fmt.Sprintf("an agent stages only images of its Organization, written as %s/%s/<path>@sha256:<digest>", registry, org)
	text, ok := image.(string)
	if !ok {
		return "the image is no text: " + want
	}
	ref, ok := parseImage(text)
	switch {
	case !ok:
		return fmt.Sprintf("%q is not a whole image reference in small letters with a digest: %s", text, want)
	case ref.registry != registry:
		return fmt.Sprintf("the registry %q is not that of this installation: %s", ref.registry, want)
	case ref.path[0] != org || len(ref.path) < 2:
		return fmt.Sprintf("the path %q is not one of the Organization %q: %s", strings.Join(ref.path, "/"), org, want)
	}
	return ""
}

// imageAllowed judges the image of parameters for an Application of blueprint
// and writes the refusal. Every staging is judged, and with stands, the
// parameters before the change, any image that the agent itself names. A
// staging without an image passes: its chart renders nothing without one.
func (g *Gate) imageAllowed(w http.ResponseWriter, refuse func(code, detail string), staging bool, org string, parameters, stands map[string]any) bool {
	image, named := parameters[imageParameter]
	if stood, had := stands[imageParameter]; !named || !staging && had && same(image, stood) {
		return true
	}
	registry := ""
	if g.registry != nil {
		var err error
		if registry, err = g.registry(); err != nil {
			g.log.Warn("agent project: the registry of this installation could not be read", "err", err)
			writeError(w, http.StatusServiceUnavailable, "registry-unknown", "which registry is this installation's own could not be read, so the image was not judged and nothing was written; try again")
			return false
		}
	}
	if refused := imageRefusal(image, registry, org); refused != "" {
		refuse("image-refused", refused+". Nothing was written.")
		return false
	}
	return true
}
