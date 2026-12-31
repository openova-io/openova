package store

// ErasureColumns lists, for the guard and the walk over the whole schema,
// every column the erasure settles as "table.column" with its kind: text,
// jsonb or list.
func ErasureColumns() map[string]string {
	out := map[string]string{}
	for _, c := range erasureSearch() {
		out[c.table+"."+c.column] = map[erasureKind]string{erasureText: "text", erasureJSON: "jsonb", erasureList: "list"}[c.kind]
	}
	return out
}

// ErasureEndDay is the SQL of an end day, for the comparison with the calendar.
func ErasureEndDay(at, months string) string { return erasureEndDay(at, months) }
