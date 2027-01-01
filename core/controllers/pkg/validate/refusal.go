package validate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// refusalOf turns the failing leaves of an order into sentences for the person
// who ordered. It reads the title, the limits and the description of each
// setting from the schema that refused it, so a limit is written once.
func refusalOf(ve *jsonschema.ValidationError, schemaBytes []byte, parameters interface{}) string {
	var schema map[string]interface{}
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		return ve.Message
	}
	seen := map[string]bool{}
	var out []string
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) > 0 {
			for _, c := range e.Causes {
				walk(c)
			}
			return
		}
		if s := sentence(e, schema, parameters); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	walk(ve)
	sort.Strings(out)
	return strings.Join(out, " ")
}

// sentence says what one setting takes. The value is repeated only where it is
// a number: a string may be a secret.
func sentence(e *jsonschema.ValidationError, schema map[string]interface{}, parameters interface{}) string {
	field, value := schema, parameters
	path := []string{}
	for _, raw := range strings.Split(strings.TrimPrefix(e.InstanceLocation, "/"), "/") {
		if raw == "" {
			continue
		}
		key := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		path = append(path, key)
		field, value = child(field, value, key)
	}
	name, _ := field["title"].(string)
	if name == "" {
		name = strings.Join(path, ".")
	}
	if name == "" {
		name = "The order"
	}
	hint, _ := field["description"].(string)
	keyword := e.KeywordLocation[strings.LastIndex(e.KeywordLocation, "/")+1:]
	asked := ""
	if n, ok := value.(float64); ok {
		asked = "; you asked for " + number(n)
	}
	limit, isNumber := field[keyword].(float64)
	switch {
	case keyword == "maximum" && isNumber:
		return fmt.Sprintf("%s can be at most %s%s.", name, number(limit), asked)
	case keyword == "minimum" && isNumber:
		return fmt.Sprintf("%s must be at least %s%s.", name, number(limit), asked)
	case keyword == "type" && field["type"] == "integer":
		return fmt.Sprintf("%s must be a whole number%s.", name, asked)
	case keyword == "pattern" || keyword == "format":
		return strings.TrimSpace(fmt.Sprintf("%s does not take this value. %s", name, hint))
	}
	return fmt.Sprintf("%s: %s.", name, strings.TrimSuffix(e.Message, "."))
}

// child is the schema and the value one step below; both may be nil.
func child(field map[string]interface{}, value interface{}, key string) (map[string]interface{}, interface{}) {
	if list, ok := value.([]interface{}); ok {
		next, _ := field["items"].(map[string]interface{})
		if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(list) {
			return next, list[i]
		}
		return next, nil
	}
	props, _ := field["properties"].(map[string]interface{})
	next, _ := props[key].(map[string]interface{})
	object, _ := value.(map[string]interface{})
	return next, object[key]
}

func number(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
