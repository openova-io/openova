package store

import (
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
)

// maxSettingDepth is how deep a setting of an application may nest. The
// database reads JSON by recursion and refuses a document that nests too deep.
const maxSettingDepth = 64

// appSetting names one setting of one application and the bytes it takes in
// the event.
type appSetting struct {
	app, name string
	size      int
}

// storableAppConfigs returns the customer's settings of his applications that
// the order.placed event can carry in room bytes. The event is written in the
// transaction that takes the money, so a value the database or the outbox
// refuses would end the payment. Such a value is left out and named in the log
// (never its content, which can be a password); the application starts with its
// own default. When the rest is too long, the longest values go first, so a
// short one is not lost for a long one beside it.
func storableAppConfigs(orderID string, configs map[string]map[string]any, room int) map[string]map[string]any {
	if len(configs) == 0 {
		return configs
	}
	out := make(map[string]map[string]any, len(configs))
	var kept []appSetting
	total := len("{}")
	for app, settings := range configs {
		if strings.ContainsRune(app, 0) {
			logSettingLeftOut(orderID, app, "", "the name holds a character the database does not take")
			continue
		}
		out[app] = make(map[string]any, len(settings))
		total += jsonSize(app) + len(`:{},`)
		for name, value := range settings {
			if strings.ContainsRune(name, 0) || !storableValue(value, maxSettingDepth) {
				logSettingLeftOut(orderID, app, name, "it holds a character the database does not take, or nests too deep")
				continue
			}
			size := jsonSize(name) + len(`:,`) + jsonSize(value)
			out[app][name] = value
			total += size
			kept = append(kept, appSetting{app: app, name: name, size: size})
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if a.size != b.size {
			return a.size > b.size
		}
		return a.app+"\x00"+a.name < b.app+"\x00"+b.name
	})
	for _, s := range kept {
		if total <= room {
			return out
		}
		delete(out[s.app], s.name)
		total -= s.size
		logSettingLeftOut(orderID, s.app, s.name, "it is too long")
	}
	if total > room { // the names of the applications alone are too long
		logSettingLeftOut(orderID, "", "", "the names of the applications are too long")
		return nil
	}
	return out
}

// storableValue reports whether the JSONB column takes the value: no NUL in a
// text or a name, and no deeper than depth.
func storableValue(value any, depth int) bool {
	if depth == 0 {
		return false
	}
	switch v := value.(type) {
	case string:
		return !strings.ContainsRune(v, 0)
	case []any:
		for _, item := range v {
			if !storableValue(item, depth-1) {
				return false
			}
		}
	case map[string]any:
		for name, item := range v {
			if strings.ContainsRune(name, 0) || !storableValue(item, depth-1) {
				return false
			}
		}
	}
	return true
}

// jsonSize is the length of v as the event writes it. What came from a JSON
// answer can always be written as one.
func jsonSize(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}

func logSettingLeftOut(orderID, app, name, reason string) {
	slog.Warn("checkout: a setting of an application is left out of the paid order, the application starts with its default",
		"order_id", orderID, "app", shortName(app), "setting", shortName(name), "reason", reason)
}

// shortName keeps a name the customer's browser sent from filling the log.
func shortName(name string) string {
	const most = 100
	if r := []rune(name); len(r) > most {
		return string(r[:most]) + "..."
	}
	return name
}
