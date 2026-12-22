package fluxvalues

import (
	"encoding/json"
	"reflect"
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
		"no targetPath is a whole document":   {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"d"}]}}`, `{}`},
		"a targetPath with an index":          {`{"spec":{"valuesFrom":[{"kind":"Secret","name":"d","targetPath":"a[0].b"}]}}`, `{}`},
		"no valuesKey is values.yaml by rule": {`{"spec":{"valuesFrom":[{"kind":"ConfigMap","name":"d","targetPath":"a"}]}}`, `{"a":"valuesFrom ConfigMap/d values.yaml"}`},
	} {
		release := read(t, c.release)
		if got := Of(release); !reflect.DeepEqual(got, read(t, c.want)) {
			t.Errorf("%s: %v, want %s", name, got, c.want)
		}
		if !reflect.DeepEqual(release, read(t, c.release)) {
			t.Errorf("%s: the release was changed to %v", name, release)
		}
	}
}
