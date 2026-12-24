// Package schema inspects database tables and row counts after restore,
// detecting table dropouts and unexpected row count collapses across runs.
package schema

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"lazarus/internal/config"
)

// TableInfo represents a table or collection with its estimated/exact row count.
type TableInfo struct {
	Name     string `json:"name"`
	RowCount int64  `json:"row_count"`
}

// DriftReport compares the current restored schema against a previous baseline.
type DriftReport struct {
	TotalTables      int         `json:"total_tables"`
	Tables           []TableInfo `json:"tables,omitempty"`
	MissingTables    []string    `json:"missing_tables,omitempty"`
	EmptyTables      []string    `json:"empty_tables,omitempty"`
	NewTables        []string    `json:"new_tables,omitempty"`
	HasCriticalDrift bool        `json:"has_critical_drift"`
}

// Inspect queries the local or container database and extracts all user tables and row counts.
func Inspect(ctx context.Context, engine config.Engine, queryFn func(ctx context.Context, query string) (string, error)) ([]TableInfo, error) {
	querySQL := introspectionQuery(engine)
	if querySQL == "" {
		return nil, nil
	}

	raw, err := queryFn(ctx, querySQL)
	if err != nil {
		return nil, fmt.Errorf("schema introspection query failed: %w", err)
	}

	tables := parseTableList(raw)

	// SQLite doesn't have a catalog row-count column, so count each table
	// explicitly so EmptyTables detection actually works for SQLite backups.
	if engine == config.EngineSQLite {
		for i := range tables {
			quoted := `"` + strings.ReplaceAll(tables[i].Name, `"`, `""`) + `"`
			cntRaw, cntErr := queryFn(ctx, fmt.Sprintf("SELECT count(*) FROM (SELECT 1 FROM %s LIMIT 1);", quoted))
			if cntErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			if c, parseErr := strconv.ParseInt(strings.TrimSpace(cntRaw), 10, 64); parseErr == nil {
				tables[i].RowCount = c
			}
		}
	}

	if engine == config.EngineMySQL {
		if err := confirmEmptyMySQLTables(ctx, tables, queryFn); err != nil {
			return nil, err
		}
	}

	return tables, nil
}

// confirmEmptyMySQLTables looks inside every table that table_rows calls
// empty. It is an estimate InnoDB updates in the background, so it often still
// reads 0 for a table that was filled moments ago by the restore.
func confirmEmptyMySQLTables(ctx context.Context, tables []TableInfo, queryFn func(ctx context.Context, query string) (string, error)) error {
	var selects []string
	flush := func() error {
		if len(selects) == 0 {
			return nil
		}
		raw, err := queryFn(ctx, strings.Join(selects, " UNION ALL "))
		if err != nil {
			return fmt.Errorf("count rows of tables reported empty: %w", err)
		}
		selects = selects[:0]
		for _, line := range strings.Split(raw, "\n") {
			idx, count, ok := strings.Cut(strings.TrimSpace(line), "\t")
			i, err := strconv.Atoi(idx)
			n, err2 := strconv.ParseInt(count, 10, 64)
			if ok && err == nil && err2 == nil && i >= 0 && i < len(tables) {
				tables[i].RowCount = n
			}
		}
		return nil
	}
	for i, t := range tables {
		if t.RowCount != 0 {
			continue
		}
		selects = append(selects, fmt.Sprintf("SELECT %d, (SELECT count(*) FROM (SELECT 1 FROM `%s` LIMIT 1) t)", i, strings.ReplaceAll(t.Name, "`", "``")))
		if len(selects) == 200 { // keeps the command line within its limit
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func introspectionQuery(engine config.Engine) string {
	switch engine {
	case config.EnginePostgres:
		// Check table non-emptiness across all user schemas using LIMIT 1
		// (avoiding full-table scans on multi-GB dumps while keeping public
		// table names unqualified for compatibility with schema_baseline).
		return `SELECT CASE WHEN schemaname = 'public' THEN tablename ELSE schemaname || '.' || tablename END, (xpath('/row/cnt/text()', query_to_xml(format('SELECT count(*) AS cnt FROM (SELECT 1 FROM %I.%I LIMIT 1) _t', schemaname, tablename), false, true, '')))[1]::text::bigint FROM pg_catalog.pg_tables WHERE schemaname !~ '^pg_' AND schemaname <> 'information_schema' ORDER BY schemaname, tablename;`
	case config.EngineMySQL:
		return "SELECT table_name, COALESCE(table_rows, -1) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE' ORDER BY table_name;"
	case config.EngineSQLite:
		return "SELECT name, -1 FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name;"
	case config.EngineMongoDB:
		return "db.getCollectionNames().sort().map(c => c + '|' + db.getCollection(c).countDocuments()).join('\\n')"
	default:
		return ""
	}
}

// parseTableList parses lines formatted as "table_name [delimiter] count".
func parseTableList(raw string) []TableInfo {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	var tables []TableInfo
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		var name string
		var count int64 = -1

		if idx := strings.LastIndex(l, "|"); idx >= 0 {
			name = strings.TrimSpace(l[:idx])
			if parsed, err := strconv.ParseInt(strings.TrimSpace(l[idx+1:]), 10, 64); err == nil {
				count = parsed
			}
		} else if idx := strings.LastIndex(l, "\t"); idx >= 0 {
			name = strings.TrimSpace(l[:idx])
			if parsed, err := strconv.ParseInt(strings.TrimSpace(l[idx+1:]), 10, 64); err == nil {
				count = parsed
			}
		} else {
			fields := strings.Fields(l)
			name = fields[0]
			if len(fields) > 1 {
				if parsed, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					count = parsed
				}
			}
		}

		if name != "" {
			tables = append(tables, TableInfo{Name: name, RowCount: count})
		}
	}
	sort.Slice(tables, func(i, j int) bool {
		return tables[i].Name < tables[j].Name
	})
	return tables
}

// Compare checks current tables against the baseline snapshot.
func Compare(current, baseline []TableInfo) DriftReport {
	currMap := make(map[string]int64, len(current))
	for _, t := range current {
		currMap[t.Name] = t.RowCount
	}

	baseMap := make(map[string]int64, len(baseline))
	for _, t := range baseline {
		baseMap[t.Name] = t.RowCount
	}

	var missing []string
	var empty []string
	var newTables []string

	for bName, bCount := range baseMap {
		cCount, exists := currMap[bName]
		if !exists {
			missing = append(missing, bName)
		} else if bCount > 0 && cCount == 0 {
			empty = append(empty, bName)
		}
	}

	for cName := range currMap {
		if _, exists := baseMap[cName]; !exists && len(baseline) > 0 {
			newTables = append(newTables, cName)
		}
	}

	sort.Strings(missing)
	sort.Strings(empty)
	sort.Strings(newTables)

	return DriftReport{
		TotalTables:      len(current),
		Tables:           current,
		MissingTables:    missing,
		EmptyTables:      empty,
		NewTables:        newTables,
		HasCriticalDrift: len(missing) > 0 || len(empty) > 0,
	}
}

// CompareWithNames checks current tables against expected table names.
func CompareWithNames(current []TableInfo, expectedNames []string) DriftReport {
	baseline := make([]TableInfo, len(expectedNames))
	for i, name := range expectedNames {
		baseline[i] = TableInfo{Name: name, RowCount: 1}
	}
	return Compare(current, baseline)
}
