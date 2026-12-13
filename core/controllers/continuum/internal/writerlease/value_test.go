package writerlease

import (
	"testing"

	"sigs.k8s.io/yaml"
)

func TestValueRoundTrip(t *testing.T) {
	for _, v := range []Value{{Region: "fsn"}, {Region: "hel", PromotedFrom: "fsn"}} {
		got, err := ParseValue(RenderValue(v))
		if err != nil || got != v {
			t.Fatalf("round trip of %+v: %+v err=%v", v, got, err)
		}
	}
	got, err := ParseValue([]byte("region: \" me-east-215-a \"\n"))
	if err != nil || got.Region != "me-east-215-a" {
		t.Fatalf("spaced region: %+v err=%v", got, err)
	}
}

func TestParseValueRefuses(t *testing.T) {
	for _, in := range []string{
		"",
		"region: \"\"\n",
		"region: FSN\n",
		"region: fsn/../x\n",
		"region: fsn\npromotedFrom: \"a b\"\n",
		"region: [fsn]\n",
	} {
		if v, err := ParseValue([]byte(in)); err == nil {
			t.Errorf("ParseValue(%q) = %+v, want an error", in, v)
		}
	}
}

func TestValuePaths(t *testing.T) {
	if got := ValuePath("t1.omani.works"); got != "clusters/t1.omani.works/continuum/writer.yaml" {
		t.Errorf("ValuePath = %s", got)
	}
	if got := RenderedPath("t1.omani.works", "hel"); got != "clusters/t1.omani.works/regions/hel/writer.yaml" {
		t.Errorf("RenderedPath = %s", got)
	}
}

// Only the writer region runs the writer-side releases; every other region
// runs the edge releases.
func TestRenderConfigMap(t *testing.T) {
	for _, c := range []struct {
		region, writer string
		hr, edge       string
	}{
		{"fsn", "fsn", "false", "true"},
		{"hel", "fsn", "true", "false"},
	} {
		var cm struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		}
		body := RenderConfigMap(c.region, c.writer)
		if err := yaml.Unmarshal(body, &cm); err != nil {
			t.Fatalf("render for %s does not parse: %v", c.region, err)
		}
		if cm.Kind != "ConfigMap" || cm.Metadata.Name != "sovereign-writer" || cm.Metadata.Namespace != "flux-system" {
			t.Fatalf("render for %s: %+v", c.region, cm)
		}
		if cm.Data["SOVEREIGN_WRITER_REGION_ID"] != c.writer || cm.Data["SECONDARY_HR_SUSPEND"] != c.hr || cm.Data["SECONDARY_EDGE_SUSPEND"] != c.edge {
			t.Fatalf("render for %s with writer %s: %v, want hr=%s edge=%s", c.region, c.writer, cm.Data, c.hr, c.edge)
		}
		if renderedWriter(body) != c.writer {
			t.Fatalf("renderedWriter = %q, want %q", renderedWriter(body), c.writer)
		}
	}
	if renderedWriter([]byte("::")) != "" || renderedWriter(nil) != "" {
		t.Fatal("renderedWriter of garbage or nothing must be empty")
	}
}
