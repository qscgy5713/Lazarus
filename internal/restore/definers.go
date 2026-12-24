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

	"lazarus/internal/sandbox"
)

// mysqldump keeps the DEFINER account of every view, trigger and routine, but
// not the account itself. Using such an object in a fresh sandbox fails with
// ERROR 1449, which would report a good backup as broken.
const mysqlNamePattern = "(`(?:[^`]|``)*`|'(?:[^']|'')*'|\"(?:[^\"]|\"\")*\"|[A-Za-z0-9_$.%-]+)"

var (
	definerRe    = regexp.MustCompile(`(?i)\bDEFINER\s*=\s*` + mysqlNamePattern + `\s*@\s*` + mysqlNamePattern)
	createUserRe = regexp.MustCompile(`(?i)^\s*CREATE\s+USER\b`)
	accountRe    = regexp.MustCompile(mysqlNamePattern + `\s*@\s*` + mysqlNamePattern)
	flushRe      = regexp.MustCompile(`(?i)^\s*(?:/\*!\d*\s*)?FLUSH\s+PRIVILEGES\b`)
)

type mysqlAccount struct{ user, host string }

// scanDefiners streams r looking for the accounts its DEFINER clauses name.
// Accounts the dump creates itself are left out: creating them first would make
// those statements fail. flushes reports a FLUSH PRIVILEGES statement.
func scanDefiners(r io.Reader) (accounts []mysqlAccount, flushes bool) {
	found := map[mysqlAccount]bool{}
	created := map[mysqlAccount]bool{}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readLine(br)
		switch {
		case strings.HasPrefix(line, "INSERT INTO "): // bulk of the file, only data
		case createUserRe.MatchString(line):
			for _, m := range accountRe.FindAllStringSubmatch(line, -1) {
				created[mysqlAccount{unquoteMySQLName(m[1]), unquoteMySQLName(m[2])}] = true
			}
		case flushRe.MatchString(line):
			flushes = true
		default:
			for _, m := range definerRe.FindAllStringSubmatch(line, -1) {
				a := mysqlAccount{unquoteMySQLName(m[1]), unquoteMySQLName(m[2])}
				// mysql.sys and friends are reserved and always exist.
				if a.user != "" && !strings.HasPrefix(a.user, "mysql.") && !strings.HasPrefix(a.user, "mariadb.") {
					found[a] = true
				}
			}
		}
		if err != nil {
			break
		}
	}
	for a := range found {
		if !created[a] {
			accounts = append(accounts, a)
		}
	}
	sort.Slice(accounts, func(i, j int) bool {
		if accounts[i].user != accounts[j].user {
			return accounts[i].user < accounts[j].user
		}
		return accounts[i].host < accounts[j].host
	})
	return accounts, flushes
}

func unquoteMySQLName(s string) string {
	if len(s) >= 2 && strings.IndexByte("`'\"", s[0]) >= 0 {
		q := s[:1]
		return strings.ReplaceAll(s[1:len(s)-1], q+q, q)
	}
	return s
}

func quoteMySQLLiteral(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

func definerSQL(accounts []mysqlAccount, password string) string {
	var sql strings.Builder
	for _, a := range accounts {
		name := quoteMySQLLiteral(a.user) + "@" + quoteMySQLLiteral(a.host)
		fmt.Fprintf(&sql, "CREATE USER IF NOT EXISTS %s IDENTIFIED BY %s;\nGRANT ALL PRIVILEGES ON *.* TO %s;\n",
			name, quoteMySQLLiteral(password), name)
	}
	return sql.String()
}

// restoreRootSQL gives root the sandbox password back. A dump of the mysql
// system database replaces it with the source server's, which takes effect at
// FLUSH PRIVILEGES (mysqldump --flush-privileges) and would lock the checks
// out. It has to run in the restore's own, still authenticated session.
func restoreRootSQL() string {
	pw := quoteMySQLLiteral(sandbox.Password())
	return "\nCREATE USER IF NOT EXISTS 'root'@'localhost' IDENTIFIED BY " + pw + ";\n" +
		"ALTER USER 'root'@'localhost' IDENTIFIED BY " + pw + ";\n" +
		"GRANT ALL PRIVILEGES ON *.* TO 'root'@'localhost' WITH GRANT OPTION;\n"
}

// ensureDefiners creates the accounts with full rights; the sandbox is
// disposable and holds nothing but this backup. A name the server rejects is
// skipped rather than failing the drill: if anything needs that account, the
// check using it reports ERROR 1449.
func ensureDefiners(ctx context.Context, sb *sandbox.Sandbox, accounts []mysqlAccount) error {
	if len(accounts) == 0 {
		return nil
	}
	pw := make([]byte, 16)
	_, _ = rand.Read(pw)
	_, _, _ = sb.ExecOutput(ctx, definerSQL(accounts, hex.EncodeToString(pw)), []string{"MYSQL_PWD=" + sandbox.Password()},
		"mysql", "--user=root", "--default-character-set=utf8mb4", "--force")
	return ctx.Err()
}
