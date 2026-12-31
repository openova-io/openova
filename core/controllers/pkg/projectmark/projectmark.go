// Package projectmark is the mark of the project an Application belongs to.
// catalyst-api writes it on what an agent of the project creates and lets that
// agent change nothing without it (its package agentproject); the
// application-controller renders the releases of a marked Application so that
// they take over no object they did not make.
package projectmark

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// Label names the project on an Application, in its file in Git.
const Label = "catalyst.openova.io/project"

// Marked reports whether app carries the mark, of whichever project.
func Marked(app *unstructured.Unstructured) bool {
	_, marked := app.GetLabels()[Label]
	return marked
}
