package writerlease

import "github.com/openova-io/openova/core/controllers/continuum/internal/controller"

// wireIt gives a controller of the joint model what cmd/main.go gives it.
func wireIt(c *controller.Controller, p *Promoter) {
	c.PromotedFrom, c.GitWriter, c.Rights = p.PromotedFrom, p.Holder.Writer, p.Rights()
}
