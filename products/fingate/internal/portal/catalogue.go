package portal

import (
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
)

// families maps the api name of a document a partner calls to its API family.
var families = map[string]string{
	"account-info":       "accounts",
	"payment-initiation": "payments",
	"vrp":                "vrp",
	"confirmation-funds": "funds-confirmation",
	"events":             "events",
}

// API is one document of the profile as the catalogue shows it.
type API struct {
	API        string      `json:"api"`
	Title      string      `json:"title"`
	Version    string      `json:"version"`
	Family     string      `json:"family"`   // empty: the bank calls the partner, the partner does not call it
	Released   bool        `json:"released"` // the family is one an installation may serve
	Server     string      `json:"server"`
	Operations []Operation `json:"operations"`
}

// Operation is one operation of a document.
type Operation struct {
	ID      string `json:"operationId"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Summary string `json:"summary"`
	Signed  bool   `json:"signed"`
	Offered bool   `json:"offered"` // a partner may call it: its family is one a partner calls and no notOffered prefix covers it
}

// Sample is a trial request built from a document: path parameters stay {name}, header values
// and body strings are for the developer to fill.
type Sample struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    any               `json:"body,omitempty"`
}

// Catalogue is what the documents of one profile offer.
type Catalogue struct {
	Profile string `json:"profile"`
	APIs    []API  `json:"apis"`
	samples map[string]Sample
}

type parameter struct {
	Ref      string `yaml:"$ref"`
	Name     string `yaml:"name"`
	In       string `yaml:"in"`
	Required bool   `yaml:"required"`
}

type schema struct {
	Ref        string             `yaml:"$ref"`
	Type       string             `yaml:"type"`
	Required   []string           `yaml:"required"`
	Properties map[string]*schema `yaml:"properties"`
	Items      *schema            `yaml:"items"`
	Enum       []any              `yaml:"enum"`
	AllOf      []*schema          `yaml:"allOf"`
	OneOf      []*schema          `yaml:"oneOf"`
	AnyOf      []*schema          `yaml:"anyOf"`
}

type document struct {
	Info struct {
		Title   string `yaml:"title"`
		Version string `yaml:"version"`
	} `yaml:"info"`
	Servers    []struct{ URL string } `yaml:"servers"`
	Paths      map[string]map[string]yaml.Node
	Components struct {
		Parameters map[string]parameter `yaml:"parameters"`
		Schemas    map[string]*schema   `yaml:"schemas"`
	} `yaml:"components"`
}

type operation struct {
	ID          string      `yaml:"operationId"`
	Summary     string      `yaml:"summary"`
	Parameters  []parameter `yaml:"parameters"`
	RequestBody *struct {
		Content map[string]struct {
			Schema *schema `yaml:"schema"`
		} `yaml:"content"`
	} `yaml:"requestBody"`
}

var placeholders = map[string]string{
	"authorization":     "Bearer <access token>",
	"x-idempotency-key": "<a key unique to this request>",
	"x-jws-signature":   "<the detached JWS of the body>",
}

// NewCatalogue reads the documents of p from fsys, the profile folder.
func NewCatalogue(p *profile.Profile, fsys fs.FS) (*Catalogue, error) {
	c := &Catalogue{Profile: p.ID, samples: map[string]Sample{}}
	for _, d := range p.Documents {
		raw, err := fs.ReadFile(fsys, d.File)
		if err != nil {
			return nil, fmt.Errorf("portal: %w", err)
		}
		var doc document
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("portal: %s: %w", d.File, err)
		}
		if len(doc.Servers) != 1 {
			return nil, fmt.Errorf("portal: %s must name exactly one server", d.File)
		}
		a := API{API: d.API, Title: doc.Info.Title, Version: doc.Info.Version, Family: families[d.API],
			Server: strings.TrimSuffix(doc.Servers[0].URL, "/")}
		a.Released = slices.Contains(definitions.Released, a.Family)
		for path, item := range doc.Paths {
			for method, node := range item {
				m := strings.ToUpper(method)
				if !slices.Contains([]string{"GET", "PUT", "POST", "DELETE", "PATCH"}, m) {
					continue
				}
				var op operation
				if err := node.Decode(&op); err != nil || op.ID == "" {
					return nil, fmt.Errorf("portal: %s: %s %s has no readable operationId", d.File, m, path)
				}
				o := Operation{ID: op.ID, Method: m, Path: path, Summary: op.Summary,
					Offered: a.Family != "" && !p.NotOfferedPath(path)}
				s := Sample{Method: m, Path: a.Server + path, Headers: map[string]string{}}
				var query []string
				for _, prm := range op.Parameters {
					if prm.Ref != "" {
						prm = doc.Components.Parameters[strings.TrimPrefix(prm.Ref, "#/components/parameters/")]
					}
					o.Signed = o.Signed || (prm.In == "header" && strings.EqualFold(prm.Name, profile.SignatureHeader) && prm.Required)
					switch {
					case !prm.Required:
					case prm.In == "header":
						s.Headers[prm.Name] = placeholders[strings.ToLower(prm.Name)]
						if s.Headers[prm.Name] == "" {
							s.Headers[prm.Name] = "<" + prm.Name + ">"
						}
					case prm.In == "query":
						query = append(query, prm.Name+"=<"+prm.Name+">")
					}
				}
				if len(query) > 0 {
					s.Path += "?" + strings.Join(query, "&")
				}
				if op.RequestBody != nil {
					for _, ct := range []string{"application/json; charset=utf-8", "application/json"} {
						if mt, ok := op.RequestBody.Content[ct]; ok && s.Body == nil {
							s.Body = doc.skeleton(mt.Schema, 0)
							s.Headers["Content-Type"] = "application/json"
						}
					}
				}
				a.Operations = append(a.Operations, o)
				c.samples[d.API+"/"+op.ID] = s
			}
		}
		sort.Slice(a.Operations, func(i, j int) bool {
			x, y := a.Operations[i], a.Operations[j]
			return x.Path < y.Path || (x.Path == y.Path && x.Method < y.Method)
		})
		c.APIs = append(c.APIs, a)
	}
	return c, nil
}

// Sample returns the trial request of one operation of one document.
func (c *Catalogue) Sample(api, operationID string) (Sample, bool) {
	s, ok := c.samples[api+"/"+operationID]
	return s, ok
}

// skeleton is a value of s that holds every required property: strings are empty, numbers
// zero, an enumeration its first value and an array one element.
func (d *document) skeleton(s *schema, depth int) any {
	for s != nil && s.Ref != "" && depth < 16 {
		s = d.Components.Schemas[strings.TrimPrefix(s.Ref, "#/components/schemas/")]
		depth++
	}
	if s == nil || depth >= 16 {
		return nil
	}
	switch {
	case len(s.AllOf) > 0:
		out := map[string]any{}
		for _, part := range s.AllOf {
			if m, ok := d.skeleton(part, depth+1).(map[string]any); ok {
				for k, v := range m {
					out[k] = v
				}
			}
		}
		return out
	case len(s.OneOf) > 0:
		return d.skeleton(s.OneOf[0], depth+1)
	case len(s.AnyOf) > 0:
		return d.skeleton(s.AnyOf[0], depth+1)
	case len(s.Enum) > 0:
		return s.Enum[0]
	case s.Type == "object" || (s.Type == "" && s.Properties != nil):
		out := map[string]any{}
		for _, name := range s.Required {
			out[name] = d.skeleton(s.Properties[name], depth+1)
		}
		return out
	case s.Type == "array":
		return []any{d.skeleton(s.Items, depth+1)}
	case s.Type == "string":
		return ""
	case s.Type == "number" || s.Type == "integer":
		return 0
	case s.Type == "boolean":
		return false
	}
	return nil
}
