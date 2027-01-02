package validate

// Merge lays the settings over on base the way Helm lays values on the values
// of a chart: an object is joined key by key at every depth, everything else
// (a list, a null, a scalar) takes the place of what was there. A nested
// setting so keeps the settings beside it. Neither argument is changed.
func Merge(base, over map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		below, isObject := v.(map[string]interface{})
		under, wasObject := out[k].(map[string]interface{})
		if isObject && wasObject {
			out[k] = Merge(under, below)
			continue
		}
		out[k] = v
	}
	return out
}
