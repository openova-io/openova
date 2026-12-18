package suite

import (
	"context"
	"testing"
)

func TestPrdG13IsRegistered(t *testing.T) {
	c, ok := registry[fgeG13ID].(fgeCheck)
	if !ok || c.org != fgeOrg || c.kubectl == nil || c.fx != nil {
		t.Fatalf("PRD-G13 is registered as %#v", registry[fgeG13ID])
	}
}

func TestPrdG13NeedsARegion(t *testing.T) {
	err := fgeCheck{id: fgeG13ID, org: fgeOrg}.Run(context.Background(), &CheckContext{}, nil)
	if err == nil || err.Error() != "the run has no region" {
		t.Fatalf("want the error the run has no region, got %v", err)
	}
}
