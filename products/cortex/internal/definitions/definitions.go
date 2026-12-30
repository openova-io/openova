// Package definitions loads the sources of a cortex installation into the store.
//
// The definitions are the Application's parameters, which the chart writes as one YAML or JSON
// document under the key DataKey of the ConfigMap ConfigMapName in the program's namespace.
// This package reads its list sources; the other keys have other readers. Parse checks the
// whole list and refuses it on the first entry that breaks a rule, so a store never holds half
// of a version. A Loader watches the ConfigMap through an informer and hands every valid
// version to ApplyDefinitions of the store; a version that is refused, a ConfigMap without the
// key and a deleted ConfigMap change nothing, and the sources in use stay.
package definitions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/ingest/web"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// ConfigMapName is the default name of the ConfigMap that holds the definitions.
const ConfigMapName = "cortex-definitions"

// DataKey is the key of the ConfigMap's data that holds the definitions document.
const DataKey = "definitions.yaml"

// MaxSources is the largest number of sources an installation defines.
const MaxSources = 500

// The forms of the configuration schema of bp-cortex.
var (
	idForm      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)
	readerForm  = regexp.MustCompile(`^(user|group|agent):[^\s]{1,200}$|^org:members$`)
	managerForm = regexp.MustCompile(`^(user|group):[^\s]{1,200}$`)
	connectors  = map[string]bool{"upload": true, "git": true, "web": true}
	// credentialForm is the name of a user secret of the Org in the secret store.
	credentialForm = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)
)

// GitConfig is the configuration of a git source as the store keeps it in SourceDefinition.Config:
// the https address, the branch or tag (default main), the path patterns and the name of the
// Org's user secret that holds the credential. It holds the credential's name, never its value.
type GitConfig struct {
	URL        string   `json:"url"`
	Ref        string   `json:"ref"`
	Paths      []string `json:"paths,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// WebConfig is the configuration of a web source as the store keeps it in SourceDefinition.Config:
// the https addresses of its pages.
type WebConfig struct {
	URLs []string `json:"urls"`
}

// connectorBlock is the connector of an entry: its type, the block of its type, the name of a git
// source's credential and the schedule of its syncs.
type connectorBlock struct {
	Type       string     `json:"type"`
	Git        *GitConfig `json:"git"`
	Web        *WebConfig `json:"web"`
	Credential string     `json:"credential"`
	Schedule   string     `json:"schedule"`
}

type entry struct {
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Connector *connectorBlock `json:"connector"`
	Access    *struct {
		Readers  []string `json:"readers"`
		Managers []string `json:"managers"`
	} `json:"access"`
	Chunk json.RawMessage `json:"chunk"`
}

// Parse returns the sources of a definitions document. A key the schema requires is refused
// when it is missing or null. chunk and its keys take the schema's defaults (512 tokens, an
// overlap of 64) when they are missing and are refused when they are null; the overlap must be
// less than the tokens. The digest of each is the SHA-256 of
// its entry in canonical JSON (keys sorted, no space), so a change of any field of the entry
// changes it and a change of layout does not.
func Parse(doc []byte) ([]store.SourceDefinition, error) {
	j, err := yaml.YAMLToJSON(doc)
	if err != nil {
		return nil, fmt.Errorf("definitions: not YAML: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(j, &top); err != nil || top == nil {
		return nil, errors.New("definitions: the document is not an object")
	}
	// A missing or null sources is refused: only an explicit empty list means no sources, so a
	// typo or an empty chart value cannot delete every source of the installation.
	s, ok := top["sources"]
	if !ok || string(s) == "null" {
		return nil, errors.New("definitions: the document has no list sources; write sources: [] for none")
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(s, &raws); err != nil {
		return nil, errors.New("definitions: sources is not a list")
	}
	if len(raws) > MaxSources {
		return nil, fmt.Errorf("definitions: %d sources, at most %d", len(raws), MaxSources)
	}
	defs := make([]store.SourceDefinition, 0, len(raws))
	seen := map[string]bool{}
	for i, raw := range raws {
		var e entry
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, fmt.Errorf("definitions: sources[%d] is not a source: %w", i, err)
		}
		if err := check(e); err != nil {
			return nil, fmt.Errorf("definitions: sources[%d] %q: %w", i, e.ID, err)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("definitions: source %q is defined twice", e.ID)
		}
		seen[e.ID] = true
		chunk, err := chunkOf(e.Chunk)
		if err != nil {
			return nil, fmt.Errorf("definitions: sources[%d] %q: %w", i, e.ID, err)
		}
		var v any
		_ = json.Unmarshal(raw, &v)
		canonical, _ := json.Marshal(v)
		sum := sha256.Sum256(canonical)
		config, err := configOf(*e.Connector)
		if err != nil {
			return nil, fmt.Errorf("definitions: sources[%d] %q: %w", i, e.ID, err)
		}
		defs = append(defs, store.SourceDefinition{ID: e.ID, Title: e.Title, Digest: hex.EncodeToString(sum[:]),
			Readers: e.Access.Readers, Managers: e.Access.Managers, Connector: e.Connector.Type, Chunk: chunk, Config: config})
	}
	return defs, nil
}

// configOf checks the connector's own block and returns it as the store keeps it: a git source
// needs connector.git with an https address the connector's rules admit, a ref (default main)
// and path patterns; connector.credential names the Org's user secret mounted into the fetch Job.
// A web source needs connector.web with the addresses of its pages and takes no credential. A
// git or web source may name a schedule; an upload source takes none of these.
func configOf(b connectorBlock) ([]byte, error) {
	if b.Schedule != "" && b.Type == "upload" {
		return nil, errors.New("connector.schedule is for a git or web source, not upload")
	}
	if err := checkSchedule(b.Schedule); err != nil {
		return nil, err
	}
	switch b.Type {
	case "git":
		if b.Web != nil {
			return nil, errors.New("connector.web is for a web source, not git")
		}
		return gitConfig(b.Git, b.Credential)
	case "web":
		if b.Git != nil || b.Credential != "" {
			return nil, errors.New("connector.git and connector.credential are for a git source, not web")
		}
		if b.Web == nil {
			return nil, errors.New("a web source needs connector.web with its urls")
		}
		if err := web.Check(b.Web.URLs); err != nil {
			return nil, fmt.Errorf("connector.web.urls: %w", err)
		}
		return json.Marshal(b.Web)
	}
	if b.Git != nil || b.Web != nil || b.Credential != "" {
		return nil, fmt.Errorf("connector.git, connector.web and connector.credential are not for a source of type %s", b.Type)
	}
	return nil, nil
}

// The fields of a schedule, minute to day of the week, as Kubernetes reads them in UTC: a list
// of a number, a range or '*', each with an optional step. Names and the @ forms are not read.
// The chart's cronjob-sync.yaml checks a schedule with the same number forms.
var scheduleFields = []struct {
	name, number, bounds string
}{
	{"minute", `[0-5]?[0-9]`, "0 to 59"},
	{"hour", `[01]?[0-9]|2[0-3]`, "0 to 23"},
	{"day of the month", `[1-9]|[12][0-9]|3[01]`, "1 to 31"},
	{"month", `[1-9]|1[0-2]`, "1 to 12"},
	{"day of the week", `[0-6]`, "0 to 6"},
}

// fieldForms are the forms of the fields of a schedule, in the order of scheduleFields.
var fieldForms = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(scheduleFields))
	for i, f := range scheduleFields {
		n := `(` + f.number + `)`
		item := `(\*|` + n + `(-` + n + `)?)(/[1-9][0-9]?)?`
		out[i] = regexp.MustCompile(`^` + item + `(,` + item + `)*$`)
	}
	return out
}()

var rangeForm = regexp.MustCompile(`([0-9]+)-([0-9]+)`)

// checkSchedule refuses a schedule that is not five such fields or names a range whose start
// is past its end; the empty schedule means the source syncs only when someone asks.
func checkSchedule(s string) error {
	if s == "" {
		return nil
	}
	fields := strings.Split(s, " ")
	if len(fields) != len(scheduleFields) {
		return fmt.Errorf("connector.schedule %q is not five fields of a cron schedule in UTC", s)
	}
	for i, f := range scheduleFields {
		if !fieldForms[i].MatchString(fields[i]) {
			return fmt.Errorf("connector.schedule: the %s field %q is not a list of numbers %s, ranges or *", f.name, fields[i], f.bounds)
		}
		for _, r := range rangeForm.FindAllStringSubmatch(fields[i], -1) {
			lo, _ := strconv.Atoi(r[1])
			hi, _ := strconv.Atoi(r[2])
			if lo > hi {
				return fmt.Errorf("connector.schedule: the %s range %s starts past its end", f.name, r[0])
			}
		}
	}
	return nil
}

// gitConfig checks the block of a git source.
func gitConfig(g *GitConfig, credential string) ([]byte, error) {
	if g == nil {
		return nil, errors.New("a git source needs connector.git with its url")
	}
	c := *g
	if _, err := connector.CheckURL(c.URL); err != nil {
		return nil, fmt.Errorf("connector.git.url: %w", err)
	}
	if c.Ref == "" {
		c.Ref = "main"
	}
	if err := connector.CheckRef(c.Ref); err != nil {
		return nil, fmt.Errorf("connector.git.ref: %w", err)
	}
	if len(c.Paths) > 50 {
		return nil, errors.New("connector.git.paths holds more than 50 patterns")
	}
	for _, p := range c.Paths {
		if err := connector.CheckPattern(p); err != nil {
			return nil, fmt.Errorf("connector.git.paths: %w", err)
		}
	}
	if c.Credential != "" || (credential != "" && !credentialForm.MatchString(credential)) {
		return nil, fmt.Errorf("connector.credential must name a user secret matching %s", credentialForm)
	}
	c.Credential = credential
	return json.Marshal(c)
}

// check applies the rules of one entry that the store relies on.
func check(e entry) error {
	switch n := utf8.RuneCountInString(e.Title); {
	case !idForm.MatchString(e.ID):
		return fmt.Errorf("id does not match %s", idForm)
	case n < 1 || n > 120:
		return errors.New("title must be 1 to 120 characters")
	case e.Connector == nil || !connectors[e.Connector.Type]:
		return errors.New("connector.type must be upload, git or web")
	case e.Access == nil || e.Access.Readers == nil || len(e.Access.Managers) == 0:
		return errors.New("access needs readers and at least one manager")
	}
	for _, p := range e.Access.Readers {
		if !readerForm.MatchString(p) || store.CheckPrincipal(p) != nil {
			return fmt.Errorf("reader %q is not a principal", p)
		}
	}
	for _, p := range e.Access.Managers {
		if !managerForm.MatchString(p) || store.CheckPrincipal(p) != nil {
			return fmt.Errorf("manager %q is not a user or a group", p)
		}
	}
	return nil
}

// chunkOf reads the object chunk of an entry: tokens 128 to 2048 (default 512) and overlap 0 to
// 256 (default 64), less than tokens. A missing object or key takes the default; null, another
// key and a value that is not a whole number are refused.
func chunkOf(raw json.RawMessage) (store.ChunkSettings, error) {
	c := store.ChunkSettings{Tokens: 512, Overlap: 64}
	if raw == nil {
		return c, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return c, errors.New("chunk must be an object")
	}
	for k, v := range m {
		n := new(int)
		if string(v) == "null" || json.Unmarshal(v, n) != nil {
			return c, fmt.Errorf("chunk.%s must be a whole number", k)
		}
		switch k {
		case "tokens":
			c.Tokens = *n
		case "overlap":
			c.Overlap = *n
		default:
			return c, fmt.Errorf("chunk has the unknown key %s", k)
		}
	}
	if c.Tokens < 128 || c.Tokens > 2048 || c.Overlap < 0 || c.Overlap > 256 || c.Overlap >= c.Tokens {
		return c, fmt.Errorf("chunk.tokens must be 128 to 2048 and chunk.overlap 0 to 256 and less than tokens; got %d and %d", c.Tokens, c.Overlap)
	}
	return c, nil
}
