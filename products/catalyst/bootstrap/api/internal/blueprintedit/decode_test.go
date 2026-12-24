package blueprintedit

import (
	"io/fs"
	"os"
	"strings"
	"testing"
)

// TestDecodeCard: a document that two decoders can read as two cards is refused
// with a reason that names the place; the harmless forms stay accepted.
func TestDecodeCard(t *testing.T) {
	for _, c := range []struct{ name, doc, want string }{
		{"plain", live, ""},
		{"document marks and comments", "# a card\n---\n" + live + "...\n# end\n", ""},
		{"quoted values", live + "    note: \"yes\"\n    since: \"2026-01-02\"\n    ports: [8080, 1.5, true, null]\n", ""},
		{"byte-order mark", "\uFEFF" + live, "byte-order mark"},
		{"not UTF-8", live + "    note: \xff\n", "UTF-8"},
		{"second document", live + "---\n" + live, "more than one YAML document"},
		{"unreadable second document", live + "---\na: [\n", "parse"},
		{"merge key", live + "    <<: {title: Other}\n", "merge key"},
		{"anchor", strings.Replace(live, "title: Redis", "title: &t Redis", 1), "anchor or alias"},
		{"repeated key", live + "    title: Other\n", "already defined"},
		{"old boolean", live + "    note: yes\n", ".spec.card.note is not the same value"},
		{"old boolean as a key", live + "    on: x\n", ".spec.card.on is not the same value"},
		{"unquoted date", live + "    since: 2026-01-02\n", ".spec.card.since is not the same value"},
		{"in a list", live + "    list: [a, off]\n", ".spec.card.list[1] is not the same value"},
		{"key that is no string", live + "    1: x\n", "JSON cannot hold"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := DecodeCard([]byte(c.doc))
			if c.want == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("got %v; want an error naming %q", err, c.want)
			}
		})
	}
}

// TestDecodeCardAcceptsEveryCardOfTheRepository: the stricter reading refuses no
// card that the platform ships.
func TestDecodeCardAcceptsEveryCardOfTheRepository(t *testing.T) {
	repo, n := os.DirFS("../../../../../.."), 0
	for _, tree := range []string{"platform", "products"} {
		cards, err := fs.Glob(repo, tree+"/*/blueprint.yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range cards {
			raw, err := fs.ReadFile(repo, path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeCard(raw); err != nil {
				t.Errorf("%s: %v", path, err)
			}
			n++
		}
	}
	if n < 50 {
		t.Errorf("read %d cards; the path to the repository's cards is wrong", n)
	}
}
