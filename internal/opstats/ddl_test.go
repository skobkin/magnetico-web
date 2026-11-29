package opstats

import "strings"

// ddl renders a table from the living specifications. The schema is created
// by the versioned migrations; this rendering exists only so that the drift
// test can compare the living definitions (defaults and checks included)
// with what the migrations produce.
func (t tableSpec) ddl() string {
	var parts []string
	for _, c := range t.cols {
		p := c.name + " " + strings.ToUpper(c.typ)
		if c.typ == "timestamp with time zone" {
			p = c.name + " TIMESTAMPTZ"
		}
		if c.notNull {
			p += " NOT NULL"
		}
		if c.def != "" {
			p += " DEFAULT " + c.def
		}
		parts = append(parts, p)
	}
	parts = append(parts, "PRIMARY KEY ("+strings.Join(t.pk, ", ")+")")
	parts = append(parts, t.checks...)
	stmt := "CREATE TABLE " + SchemaName + "." + t.name + " (\n    " + strings.Join(parts, ",\n    ") + "\n)"
	if t.hot {
		stmt += " WITH (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.05, autovacuum_vacuum_threshold = 50, autovacuum_vacuum_cost_delay = 2)"
	}
	return stmt
}
