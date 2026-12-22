package accessintent

// kindSpecs is a complete section of each kind of target.
func kindSpecs() map[string]any {
	return map[string]any{
		"pod":      map[string]any{"selector": map[string]any{"app": "db"}},
		"ssh":      map[string]any{"host": "vm1.example.org", "principals": []any{"ops", "reader"}},
		"database": map[string]any{"cluster": "orders", "database": "orders", "modes": []any{"ro", "rw"}},
		"rdp":      map[string]any{"host": "win1.example.org", "domain": "EXAMPLE", "library": []any{"svc-a"}},
		"web":      map[string]any{"url": "https://app.example.org/", "allowedHosts": []any{"app.example.org"}},
	}
}
