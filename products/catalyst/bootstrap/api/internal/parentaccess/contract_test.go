package parentaccess

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type schemaNode struct {
	Ref                  string                `json:"$ref"`
	Required             []string              `json:"required"`
	AdditionalProperties any                   `json:"additionalProperties"`
	Properties           map[string]schemaNode `json:"properties"`
	Items                *schemaNode           `json:"items"`
	Enum                 []string              `json:"enum"`
	Defs                 map[string]schemaNode `json:"$defs"`
}

// TestTheContractNamesEveryField holds the Go types against the published
// contract in both directions, with what is always there.
func TestTheContractNamesEveryField(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../docs/contracts/sovereign-parent-access.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var root schemaNode
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	region := root.Defs["region"]
	for name, c := range map[string]struct {
		typ  reflect.Type
		node schemaNode
	}{
		"report":      {reflect.TypeFor[Report](), root},
		"egressHold":  {reflect.TypeFor[Hold](), root.Properties["egressHold"]},
		"region":      {reflect.TypeFor[Region](), region},
		"account":     {reflect.TypeFor[Fact](), region.Properties["account"]},
		"addresses":   {reflect.TypeFor[Addresses](), region.Properties["addresses"]},
		"pullSecrets": {reflect.TypeFor[PullSecrets](), region.Properties["pullSecrets"]},
		"requests":    {reflect.TypeFor[Requests](), region.Properties["requests"]},
		"rows":        {reflect.TypeFor[Rows](), region.Properties["rows"]},
		"handover":    {reflect.TypeFor[Fact](), region.Properties["handoverAccount"]},
		"called":      {reflect.TypeFor[Called](), region.Properties["requests"].Properties["called"]},
		"proof":       {reflect.TypeFor[Silence](), region.Properties["requests"].Properties["proof"]},
		"sinceThen":   {reflect.TypeFor[Fact](), region.Properties["requests"].Properties["sinceThen"]},
	} {
		var fields, always, named []string
		for _, f := range reflect.VisibleFields(c.typ) {
			if f.Anonymous {
				continue
			}
			tag, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			fields = append(fields, tag)
			if opts != "omitempty" {
				always = append(always, tag)
			}
		}
		for p := range c.node.Properties {
			named = append(named, p)
		}
		slices.Sort(fields)
		slices.Sort(always)
		slices.Sort(named)
		slices.Sort(c.node.Required)
		if !slices.Equal(fields, named) || !slices.Equal(always, c.node.Required) || c.node.AdditionalProperties != false {
			t.Errorf("%s: the answer has %v (always %v), the contract %v (always %v)", name, fields, always, named, c.node.Required)
		}
	}
	for name, want := range map[string][]string{"account": {In, Out, NotRead}, "requests": {In, Out, NotRead, NoAPI}, "rows": {Current, Behind, NotRead}} {
		if got := region.Properties[name].Properties["state"].Enum; !slices.Equal(got, want) {
			t.Errorf("the states of %s: %v, want %v", name, got, want)
		}
	}
	if got := root.Properties["state"].Enum; !slices.Equal(got, []string{In, Out, NotRead}) {
		t.Errorf("the states of the report: %v", got)
	}
}
