package firstboot

import (
	"strings"
	"testing"
)

// TestMailRelayReachesTheVariablesDocument holds the way the platform chart
// names for a mail relay (values.yaml, sovereign.smtp): the relay's settings in
// the variables document are carried, address included, into the document every
// layout renders.
func TestMailRelayReachesTheVariablesDocument(t *testing.T) {
	relay := map[string]string{
		"MAIL_MODE":         "relay",
		"MAIL_RELAY_HOST":   "relay.example.org",
		"MAIL_RELAY_PORT":   "2525",
		"MAIL_FROM":         "noreply@example.org",
		"MAIL_RELAY_SECRET": "sovereign-mail-relay",
	}
	for _, name := range layouts(t) {
		t.Run(name, func(t *testing.T) {
			v := loadLayout(t, name)
			vars, ok := v["variables"].(map[string]any)
			if !ok {
				t.Fatal("the layout holds no variables")
			}
			for k, val := range relay {
				vars[k] = val
			}
			files, err := Render(v)
			if err != nil {
				t.Fatal(err)
			}
			doc := ""
			for _, f := range files {
				if strings.HasSuffix(f.Path, "/variables.env") {
					doc = "\n" + string(f.Data)
				}
			}
			for k, val := range relay {
				if !strings.Contains(doc, "\n"+k+"="+val+"\n") {
					t.Errorf("the rendered variables document does not carry %s=%s", k, val)
				}
			}
		})
	}
}
