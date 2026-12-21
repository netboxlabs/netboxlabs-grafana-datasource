package replicacache

// showDecimals reads a DECIMAL column's values as numbers, as NetBox mode
// reads them: NetBox's API sends a decimal as a JSON number (10.5), the
// replica the text it stores ("10.50"), and Fields types the column a number.
// A value that is not a plain decimal is left as it is.
func showDecimals(rows []map[string]interface{}, e entity) {
	var names []string
	for _, col := range e.Columns {
		if isDecimalType(col.Type) {
			names = append(names, col.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	for _, row := range rows {
		for _, name := range names {
			s, ok := row[name].(string)
			if !ok {
				continue
			}
			if x, ok := parseNumber(s); ok {
				f, _ := x.Float64()
				row[name] = f
			}
		}
	}
}
