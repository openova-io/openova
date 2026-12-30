package fluxvalues

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func read(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// kit is the ConfigMaps of a kit; their documents are JSON, which is YAML.
func kit(t *testing.T) []map[string]any {
	t.Helper()
	return []map[string]any{
		read(t, `{"kind":"ConfigMap","metadata":{"name":"d","namespace":"elsewhere"},"data":{"values.yaml":"{\"store\":{\"enabled\":\"another namespace\"}}"}}`),
		read(t, `{"kind":"ConfigMap","metadata":{"name":"d"},"data":{"values.yaml":"{\"store\":{\"enabled\":true,\"size\":1}}","late":"{\"store\":{\"enabled\":false}}","text":"no map"}}`),
	}
}

func parse(text []byte) ([]map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(text, &m); err != nil {
		return nil, err
	}
	return []map[string]any{m}, nil
}

// A document that is required and cannot be read fails: without it the render
// loses what it switches on, and nobody sees it.
func TestOfRefusesAnUnreadableDocument(t *testing.T) {
	for entry, want := range map[string]string{
		`{"kind":"ConfigMap","name":"none"}`:                                 "ConfigMap/none values.yaml is required",
		`{"kind":"Secret","name":"d"}`:                                       "Secret/d values.yaml is required",
		`{"kind":"ConfigMap","name":"d","valuesKey":"text"}`:                 "ConfigMap/d text is not a YAML map",
		`{"kind":"ConfigMap","name":"d","valuesKey":"none","targetPath":""}`: "ConfigMap/d none is required",
	} {
		got, err := Of(read(t, `{"spec":{"valuesFrom":[`+entry+`]}}`), kit(t), parse)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, %v, want an error with %q", entry, got, err, want)
		}
	}
}

func TestOf(t *testing.T) {
	const secret = `{"kind":"Secret","name":"object-storage","valuesKey":"s3-access-key","targetPath":"s3.accessKey"`
	for name, c := range map[string]struct{ release, want string }{
		"no spec":                             {`{}`, `{}`},
		"values alone":                        {`{"spec":{"values":{"a":1}}}`, `{"a":1}`},
		"a required entry":                    {`{"spec":{"valuesFrom":[` + secret + `}]}}`, `{"s3":{"accessKey":"valuesFrom Secret/object-storage s3-access-key"}}`},
		"beside a value of the same map":      {`{"spec":{"values":{"s3":{"region":"r"}},"valuesFrom":[` + secret + `}]}}`, `{"s3":{"region":"r","accessKey":"valuesFrom Secret/object-storage s3-access-key"}}`},
		"over a null":                         {`{"spec":{"values":{"s3":{"accessKey":null}},"valuesFrom":[` + secret + `}]}}`, `{"s3":{"accessKey":"valuesFrom Secret/object-storage s3-access-key"}}`},
		"spec.values wins":                    {`{"spec":{"values":{"s3":{"accessKey":""}},"valuesFrom":[` + secret + `}]}}`, `{"s3":{"accessKey":""}}`},
		"a scalar above the path is kept":     {`{"spec":{"values":{"s3":false},"valuesFrom":[` + secret + `}]}}`, `{"s3":false}`},
		"an optional entry is not set":        {`{"spec":{"valuesFrom":[` + secret + `,"optional":true}]}}`, `{}`},
		"optional false is a required entry":  {`{"spec":{"valuesFrom":[` + secret + `,"optional":false}]}}`, `{"s3":{"accessKey":"valuesFrom Secret/object-storage s3-access-key"}}`},
		"a whole document of the kit":         {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"d"}]}}`, `{"store":{"enabled":true,"size":1}}`},
		"spec.values wins over a document":    {`{"spec":{"values":{"store":{"size":2}},"valuesFrom":[{"kind":"ConfigMap","name":"d"}]}}`, `{"store":{"enabled":true,"size":2}}`},
		"a later document wins":               {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"d"},{"kind":"ConfigMap","name":"d","valuesKey":"late","optional":true}]}}`, `{"store":{"enabled":false,"size":1}}`},
		"an optional document not in the kit": {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"none","optional":true}]}}`, `{}`},
		"a targetPath with an index":          {`{"spec":{"valuesFrom":[{"kind":"Secret","name":"d","targetPath":"a[0].b"}]}}`, `{}`},
		"no valuesKey is values.yaml by rule": {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"d","targetPath":"a"}]}}`, `{"a":"valuesFrom ConfigMap/d values.yaml"}`},
	} {
		release := read(t, c.release)
		if got, err := Of(release, kit(t), parse); err != nil || !reflect.DeepEqual(got, read(t, c.want)) {
			t.Errorf("%s: %v, %v, want %s", name, got, err, c.want)
		}
		if !reflect.DeepEqual(release, read(t, c.release)) {
			t.Errorf("%s: the release was changed to %v", name, release)
		}
	}
}
