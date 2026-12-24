package restore

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"lazarus/internal/config"
	"lazarus/internal/sandbox"
)

// A plain-SQL pg_dump carries the ownership of the original database with it
// ("ALTER TABLE x OWNER TO app_user;"). Those roles don't exist in a fresh
// sandbox, so the restore dies on a missing role — reporting a perfectly
// good backup as broken. Since pg_dump's own output is the only description
// of which roles it needs, scan for them and create them before restoring.
//
// pg_restore avoids this with --no-owner; psql has no equivalent, and
// stripping the statements from the stream would mean rewriting the dump
// rather than replaying it faithfully.
var (
	ownerToRe       = regexp.MustCompile(`(?i)\bOWNER\s+TO\s+("((?:[^"]|"")+)"|([A-Za-z_][A-Za-z0-9_$-]*))`)
	sessionAuthRe   = regexp.MustCompile(`(?i)\bSESSION\s+AUTHORIZATION\s+("((?:[^"]|"")+)"|([A-Za-z_][A-Za-z0-9_$-]*))`)
	grantToClause   = regexp.MustCompile(`(?i)\bGRANT\b.*?\bTO\s+([^;]+)`)
	roleTokenRe     = regexp.MustCompile(`^(?:"((?:[^"]|"")+)"|([A-Za-z_][A-Za-z0-9_$-]*))`)
	createRoleRe    = regexp.MustCompile(`(?i)^CREATE\s+(?:ROLE|USER)\s+(?:"((?:[^"]|"")+)"|([A-Za-z_][A-Za-z0-9_$-]*))`)
	copyFromStdinRe = regexp.MustCompile(`(?i)^\s*COPY\b.*\bFROM\s+stdin\s*;\s*$`)
)

// Roles that always exist or aren't real grantees.
var notRealRoles = map[string]bool{
	"public":       true,
	"current_user": true,
	"session_user": true,
	"current_role": true,
	"none":         true,
}

// maxRoleScanLine caps how much of any single line is kept in memory to test
// against the role patterns.
const maxRoleScanLine = 1024 * 1024

// maxPGIdentBytes is PostgreSQL's NAMEDATALEN - 1.
const maxPGIdentBytes = 63

// scanRoles streams r looking for roles the dump expects to exist.
func scanRoles(r io.Reader) []string {
	found := map[string]bool{}
	created := map[string]bool{} // by the dump itself, as pg_dumpall does
	roleName := func(quoted, unquoted string) string {
		if quoted != "" {
			return strings.ReplaceAll(quoted, `""`, `"`)
		}
		// PostgreSQL folds unquoted identifiers to lower case.
		return strings.ToLower(unquoted)
	}
	addRole := func(quoted, unquoted string) {
		name := roleName(quoted, unquoted)
		if name == "" || len(name) > maxPGIdentBytes {
			return
		}
		if notRealRoles[strings.ToLower(name)] {
			return
		}
		found[name] = true
	}

	br := bufio.NewReaderSize(r, 64*1024)
	inCopy := false
	for {
		line, err := readLine(br)
		if inCopy {
			if line == `\.` {
				inCopy = false
			}
			if err != nil {
				break
			}
			continue
		}

		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			if copyFromStdinRe.MatchString(trimmed) {
				inCopy = true
			} else {
				if m := createRoleRe.FindStringSubmatch(trimmed); m != nil {
					created[roleName(m[1], m[2])] = true
				}
				upper := strings.ToUpper(trimmed)
				if strings.Contains(upper, "OWNER") {
					for _, m := range ownerToRe.FindAllStringSubmatch(trimmed, -1) {
						addRole(m[2], m[3])
					}
				}
				if strings.Contains(upper, "AUTHORIZATION") {
					for _, m := range sessionAuthRe.FindAllStringSubmatch(trimmed, -1) {
						addRole(m[2], m[3])
					}
				}
				if strings.Contains(upper, "GRANT") {
					for _, m := range grantToClause.FindAllStringSubmatch(trimmed, -1) {
						grantees := m[1]
						// Strip trailing WITH GRANT OPTION / GRANTED BY ...
						if idx := strings.Index(strings.ToUpper(grantees), " WITH "); idx != -1 {
							grantees = grantees[:idx]
						}
						if idx := strings.Index(strings.ToUpper(grantees), " GRANTED BY "); idx != -1 {
							grantees = grantees[:idx]
						}
						for _, part := range strings.Split(grantees, ",") {
							p := strings.TrimSpace(part)
							p = strings.TrimPrefix(p, "GROUP ")
							p = strings.TrimPrefix(p, "group ")
							p = strings.TrimSpace(p)
							if rm := roleTokenRe.FindStringSubmatch(p); len(rm) == 3 {
								addRole(rm[1], rm[2])
							}
						}
					}
				}
			}
		}
		if err != nil {
			break // EOF or a real read error either way ends the scan
		}
	}

	roles := make([]string, 0, len(found))
	for role := range found {
		if created[role] {
			continue
		}
		roles = append(roles, role)
	}
	sort.Strings(roles) // deterministic order keeps failures reproducible
	return roles
}

// readLine returns the next line from br, trimmed of its terminator, capped
// at maxRoleScanLine bytes.
func readLine(br *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if room := maxRoleScanLine - len(line); room > 0 {
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
		}

		switch err {
		case nil:
			return strings.TrimRight(string(line), "\r\n"), nil
		case bufio.ErrBufferFull:
			continue // more of this same line still coming
		default:
			return strings.TrimRight(string(line), "\r\n"), err
		}
	}
}

func randomDollarTag() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "$lz_" + hex.EncodeToString(b) + "$"
}

func quotePGLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func quotePGIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// ensureRoles creates any of roles that don't already exist in the sandbox.
func ensureRoles(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, roles []string) error {
	if engine != config.EnginePostgres || len(roles) == 0 {
		return nil
	}

	tag := randomDollarTag()
	var sql strings.Builder
	for _, role := range roles {
		// Ensure random tag never collides with the role name itself.
		for strings.Contains(role, tag) {
			tag = randomDollarTag()
		}
		fmt.Fprintf(&sql, "DO %s BEGIN\n  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = %s) THEN\n    CREATE ROLE %s;\n  END IF;\nEND %s;\n",
			tag, quotePGLiteral(role), quotePGIdent(role), tag)
	}

	_, err := sb.Exec(ctx, sql.String(),
		"psql",
		"--username", sandbox.User(),
		"--dbname", sandbox.DBName(),
		"--set", "ON_ERROR_STOP=1",
		"--quiet",
	)
	if err != nil {
		return fmt.Errorf("pre-create roles %v: %w", roles, err)
	}
	return nil
}
