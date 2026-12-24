package restore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"lazarus/internal/check"
	"lazarus/internal/config"
	"lazarus/internal/sandbox"
)

// ErrEmpty means the restore ran without errors but left nothing behind.
var ErrEmpty = errors.New("the backup restored without errors but contains no tables or data")

const (
	mysqlDatabasesQuery = `SELECT DISTINCT table_schema FROM information_schema.tables WHERE table_schema NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema') ORDER BY table_schema`

	pgDatabasesQuery = `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname`

	// Tables owned by an extension (e.g. PostGIS) come with the image, not
	// with the backup.
	pgTableCountQuery = `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')`

	mongoDatabasesQuery = `db.adminCommand({listDatabases: 1, nameOnly: true}).databases.map(d => d.name).filter(n => !['admin', 'config', 'local'].includes(n) && db.getSiblingDB(n).getCollectionNames().some(c => !c.startsWith('system.'))).join('\n')`
)

// SelectDatabase makes sure the restore produced something and points sb's
// checks at the database that holds it: dumps with CREATE DATABASE/USE (e.g.
// mysqldump --databases) don't restore into the sandbox's default one. want is
// the configured database, empty to pick it automatically. The returned hint
// is set when several databases qualify and none was configured.
func SelectDatabase(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, want string) (hint string, err error) {
	if engine == config.EngineRedis {
		out, err := check.Query(ctx, sb, engine, "INFO keyspace")
		if err != nil {
			return "", fmt.Errorf("inspect restored data: %w", err)
		}
		if !strings.Contains(out, "keys=") {
			return "", ErrEmpty
		}
		return "", nil
	}

	found, err := databasesWithTables(ctx, sb, engine)
	if err != nil {
		return "", fmt.Errorf("inspect restored data: %w", err)
	}
	db, hint, err := chooseDatabase(found, want)
	if err != nil {
		return "", err
	}
	sb.SetDatabase(db)
	return hint, nil
}

func chooseDatabase(found []string, want string) (db, hint string, err error) {
	switch {
	case len(found) == 0:
		return "", "", ErrEmpty
	case want != "":
		if !slices.Contains(found, want) {
			return "", "", fmt.Errorf("database %q has no tables after the restore; the backup contains: %s", want, describeDatabases(found))
		}
		return want, "", nil
	case slices.Contains(found, sandbox.DBName()):
		return sandbox.DBName(), "", nil
	case len(found) == 1:
		return found[0], "", nil
	default:
		return sandbox.DBName(), fmt.Sprintf("the backup contains several databases (%s); set `database` on the target to choose the one to check", describeDatabases(found)), nil
	}
}

func describeDatabases(names []string) string {
	shown := make([]string, len(names))
	for i, n := range names {
		shown[i] = n
		if n == sandbox.DBName() {
			shown[i] = "(no database name in the dump)"
		}
	}
	return strings.Join(shown, ", ")
}

func databasesWithTables(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine) ([]string, error) {
	var listQuery string
	switch engine {
	case config.EngineMySQL:
		listQuery = mysqlDatabasesQuery
	case config.EngineMongoDB:
		listQuery = mongoDatabasesQuery
	case config.EnginePostgres:
		listQuery = pgDatabasesQuery
	default:
		return nil, fmt.Errorf("unsupported engine %q", engine)
	}
	out, err := check.Query(ctx, sb, engine, listQuery)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			names = append(names, l)
		}
	}
	if engine != config.EnginePostgres {
		return names, nil
	}

	// Postgres only shows the tables of the database it is connected to.
	defer sb.SetDatabase(sb.Database())
	var found []string
	for _, name := range names {
		sb.SetDatabase(name)
		out, err := check.Query(ctx, sb, engine, pgTableCountQuery)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(out) != "0" {
			found = append(found, name)
		}
	}
	return found, nil
}
