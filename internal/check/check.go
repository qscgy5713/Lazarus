// Package check runs SQL assertions against a freshly restored database.
//
// A restore that "succeeds" can still hand you an empty shell — the schema
// restores fine, every table is empty, and nobody notices until the day it
// matters. These checks are how a backup proves it carries actual data.
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"lazarus/internal/config"
	"lazarus/internal/sandbox"
)

// Result is the outcome of one check.
type Result struct {
	Name         string
	SQL          string
	Value        int64
	Passed       bool
	Reason       string        // why it failed, empty when passed
	Err          error         // the query itself failed to run
	RPOLag       time.Duration // computed data lag if MaxRPO check
	IsRPOCheck   bool
	RawTimestamp string
	Detail       string // what a text check found; see Summary
}

// RunAll executes every check against the sandbox, in order.
func RunAll(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, checks []config.Check) []Result {
	results := make([]Result, 0, len(checks))
	for _, c := range checks {
		results = append(results, run(ctx, sb, engine, c))
	}
	return results
}

func run(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, c config.Check) Result {
	result := Result{Name: c.Name, SQL: c.SQL}

	raw, err := Query(ctx, sb, engine, c.SQL)
	if err != nil {
		result.Err = err
		result.Reason = err.Error()
		return result
	}

	result.Judge(raw, c)
	return result
}

// Judge evaluates a query's raw output against c. sqlitecheck, which queries a
// file directly instead of a sandbox, shares it.
func (r *Result) Judge(raw string, c config.Check) {
	switch {
	case c.MaxRPO > 0:
		r.IsRPOCheck = true
		r.RawTimestamp = strings.TrimSpace(raw)
		r.Passed, r.RPOLag, r.Reason = EvaluateRPO(raw, c)
	case c.ExpectString != nil:
		r.Detail = "= " + displayText(raw)
		r.Passed, r.Reason = evaluateString(raw, c)
	case c.NotPattern != "":
		// The output may be the very data this check exists to keep private.
		r.Detail = "no prohibited match"
		r.Passed, r.Reason = evaluatePattern(raw, c)
	case c.Pattern != "":
		r.Detail = "= " + displayText(raw)
		r.Passed, r.Reason = evaluatePattern(raw, c)
	default:
		value, err := parseScalar(raw)
		if err != nil {
			r.Err = err
			r.Reason = err.Error()
			return
		}
		r.Value = value
		r.Passed, r.Reason = evaluate(value, c)
	}
}

// Summary describes what a passing check found, e.g. "= 42" or "lag 5m0s".
func (r Result) Summary() string {
	switch {
	case r.IsRPOCheck:
		return "lag " + r.RPOLag.Round(time.Second).String()
	case r.Detail != "":
		return r.Detail
	default:
		return fmt.Sprintf("= %d", r.Value)
	}
}

const maxDisplayRunes = 80

// displayText quotes a query's output for reports, cut to a readable length.
func displayText(raw string) string {
	runes := []rune(strings.TrimSpace(raw))
	if len(runes) <= maxDisplayRunes {
		return strconv.Quote(string(runes))
	}
	return fmt.Sprintf("%q... (%d characters)", string(runes[:maxDisplayRunes]), len(runes))
}

func evaluateString(raw string, c config.Check) (bool, string) {
	if c.ExpectString == nil {
		return false, "no expect_string configured"
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == *c.ExpectString {
		return true, ""
	}
	return false, fmt.Sprintf("got %s, want exactly %q", displayText(trimmed), *c.ExpectString)
}

func evaluatePattern(raw string, c config.Check) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if c.Pattern != "" {
		re, err := regexp.Compile(c.Pattern)
		if err != nil {
			return false, fmt.Sprintf("invalid regex %q: %v", c.Pattern, err)
		}
		if !re.MatchString(trimmed) {
			shown := " " + displayText(trimmed)
			if c.NotPattern != "" {
				shown = ""
			}
			return false, fmt.Sprintf("output%s did not match expected pattern %q", shown, c.Pattern)
		}
	}
	if c.NotPattern != "" {
		re, err := regexp.Compile(c.NotPattern)
		if err != nil {
			return false, fmt.Sprintf("invalid regex %q: %v", c.NotPattern, err)
		}
		if re.MatchString(trimmed) {
			return false, fmt.Sprintf("output matched prohibited pattern %q (sanitization failed; the output is not shown)", c.NotPattern)
		}
	}
	return true, ""
}

func evaluate(value int64, c config.Check) (bool, string) {
	if c.Equal == nil && c.Min == nil && c.Max == nil {
		return false, "no numeric expectation configured"
	}
	switch {
	case c.Equal != nil && value != *c.Equal:
		return false, fmt.Sprintf("got %d, want exactly %d", value, *c.Equal)
	case c.Min != nil && value < *c.Min:
		return false, fmt.Sprintf("got %d, want at least %d", value, *c.Min)
	case c.Max != nil && value > *c.Max:
		return false, fmt.Sprintf("got %d, want at most %d", value, *c.Max)
	}
	return true, ""
}

// splitRedisArgs splits a Redis command line preserving single/double quoted arguments.
func splitRedisArgs(cmd string) ([]string, error) {
	var args []string
	var cur strings.Builder
	var quote rune
	inToken := false
	for i := 0; i < len(cmd); i++ {
		ch := rune(cmd[i])
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteRune(ch)
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
			inToken = true
		case ' ', '\t', '\r', '\n':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(ch)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in redis command")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// Query runs one query against the sandbox and returns its raw output.
func Query(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, sql string) (string, error) {
	var env []string
	var args []string
	switch engine {
	case config.EnginePostgres:
		args = []string{
			"psql",
			"--username", sandbox.User(),
			"--dbname", sandbox.PostgresConn(sb.Database()),
			"--tuples-only", "--no-align",
			"--set", "ON_ERROR_STOP=1",
			"--command", sql,
		}
	case config.EngineMySQL:
		env = []string{"MYSQL_PWD=" + sandbox.Password()}
		args = []string{
			"mysql",
			"--user=root",
			// The image's client defaults to latin1, which breaks non-ASCII
			// literals in checks.
			"--default-character-set=utf8mb4",
			"--skip-column-names", "--batch",
			"--execute=" + sql,
			"--database=" + sb.Database(),
		}
	case config.EngineRedis:
		parts, err := splitRedisArgs(sql)
		if err != nil {
			return "", err
		}
		if len(parts) == 0 {
			return "", fmt.Errorf("empty redis command")
		}
		if strings.HasPrefix(parts[0], "-") {
			return "", fmt.Errorf("invalid redis command %q: must not start with '-'", parts[0])
		}
		args = append([]string{"redis-cli", "--raw"}, parts...)
	case config.EngineMongoDB:
		expr := strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
		dbLiteral, err := json.Marshal(sb.Database())
		if err != nil {
			return "", err
		}
		evalCode := fmt.Sprintf("db = db.getSiblingDB(%s); print(%s)", dbLiteral, expr)
		args = []string{
			"mongosh",
			"--username", sandbox.User(),
			"--password=" + sandbox.Password(),
			"--authenticationDatabase", "admin",
			"--quiet",
			"--eval", evalCode,
		}
	default:
		return "", fmt.Errorf("unsupported engine %q", engine)
	}

	out, _, err := sb.ExecOutput(ctx, "", env, args...)
	if err != nil {
		return "", fmt.Errorf("query failed: %w", err)
	}
	if engine == config.EngineMySQL {
		out = StripMySQLPasswordWarning(out)
	}
	if engine == config.EngineRedis {
		trimmed := strings.TrimSpace(out)
		if strings.HasPrefix(trimmed, "(error) ") || strings.HasPrefix(trimmed, "ERR ") || strings.HasPrefix(trimmed, "WRONGTYPE ") {
			return "", fmt.Errorf("redis error: %s", trimmed)
		}
	}
	return out, nil
}

// mysqlPasswordWarning is what the mysql client prints (to stderr, which
// Exec folds into the same stream) whenever --password is on the command line.
const mysqlPasswordWarning = "Using a password on the command line"

// StripMySQLPasswordWarning drops the mysql client's password warning line so
// string, pattern and timestamp checks see only the query's own output.
func StripMySQLPasswordWarning(out string) string {
	if !strings.Contains(out, mysqlPasswordWarning) {
		return out
	}
	lines := strings.Split(out, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.Contains(line, mysqlPasswordWarning) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// parseScalar pulls a single number out of a client's output. Checks are
// deliberately limited to one numeric value: "how many rows" answers almost
// every question worth asking about a restore, and keeps failures unambiguous.
func parseScalar(raw string) (int64, error) {
	cleaned := strings.TrimSpace(raw)
	// MySQL's client writes a password warning to stderr, which Exec folds
	// into the same stream; drop anything that isn't the value itself.
	lines := make([]string, 0, 2)
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, mysqlPasswordWarning) {
			continue
		}
		lines = append(lines, line)
	}

	if len(lines) == 0 {
		return 0, fmt.Errorf("query returned no rows, expected a single number")
	}
	if len(lines) > 1 {
		return 0, fmt.Errorf("query returned %d rows, expected a single number", len(lines))
	}

	value, err := strconv.ParseInt(lines[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("query returned %q, expected a single number", lines[0])
	}
	return value, nil
}

// EvaluateRPO evaluates whether the retrieved timestamp falls within the max allowed RPO lag.
func EvaluateRPO(raw string, c config.Check) (bool, time.Duration, string) {
	loc, err := time.LoadLocation(c.Timezone) // empty means UTC
	if err != nil {
		return false, 0, fmt.Sprintf("invalid timezone %q for RPO check: %v", c.Timezone, err)
	}
	tRecord, err := ParseTimestampIn(raw, loc)
	if err != nil {
		return false, 0, fmt.Sprintf("invalid timestamp for RPO check: %v", err)
	}
	now := time.Now().UTC()
	// Reject implausibly far-future timestamps (e.g. misparsed epoch units or
	// corrupted clocks) instead of silently passing with lag=0.
	if tRecord.After(now.Add(5 * time.Minute)) {
		return false, 0, fmt.Sprintf("invalid timestamp for RPO check: %s is in the future (values without an offset are read as %s; set timezone if the database stores local time)",
			tRecord.Format(time.RFC3339), loc)
	}
	var lag time.Duration
	if now.After(tRecord) {
		lag = now.Sub(tRecord)
	}
	if lag > c.MaxRPO {
		return false, lag, fmt.Sprintf("RPO exceeded: latest record timestamp %s is %s ago, exceeds max_rpo %s",
			tRecord.Format("2006-01-02 15:04:05"), lag.Round(time.Second), c.MaxRPO)
	}
	return true, lag, ""
}

// ParseTimestamp parses a timestamp string from various standard formats or
// epoch values, reading values without an offset as UTC.
func ParseTimestamp(raw string) (time.Time, error) {
	return ParseTimestampIn(raw, time.UTC)
}

// ParseTimestampIn is ParseTimestamp with values that carry no offset of their
// own (e.g. MySQL DATETIME) read as local time in loc.
func ParseTimestampIn(raw string, loc *time.Location) (time.Time, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.Trim(cleaned, `"'`)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return time.Time{}, fmt.Errorf("empty timestamp string")
	}

	// 1. Check if it's a numeric Unix epoch (seconds, ms, us, or ns)
	if val, err := strconv.ParseInt(cleaned, 10, 64); err == nil {
		if val < 0 {
			return time.Time{}, fmt.Errorf("negative unix epoch %d", val)
		}
		switch {
		case val >= 1e17: // nanoseconds
			return time.Unix(0, val).UTC(), nil
		case val >= 1e14: // microseconds
			return time.UnixMicro(val).UTC(), nil
		case val >= 1e11: // milliseconds
			return time.UnixMilli(val).UTC(), nil
		default: // seconds
			return time.Unix(val, 0).UTC(), nil
		}
	}
	if fval, err := strconv.ParseFloat(cleaned, 64); err == nil && !math.IsNaN(fval) && !math.IsInf(fval, 0) && fval >= 0 && fval < 1e11 {
		sec := int64(fval)
		nsec := int64((fval - float64(sec)) * 1e9)
		return time.Unix(sec, nsec).UTC(), nil
	}

	// 2. Common SQL and ISO time formats (including Postgres TIMESTAMPTZ with
	// fractional seconds and two-digit timezone offset like +00).
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05.999999-07",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
		time.ANSIC,
		time.UnixDate,
		time.RubyDate,
		time.RFC822,
		time.RFC822Z,
	}

	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, cleaned, loc); err == nil {
			return t.UTC(), nil
		}
	}

	return time.Time{}, fmt.Errorf("unrecognized timestamp %q (expected ISO8601, RFC3339, YYYY-MM-DD HH:MM:SS, or Unix epoch)", cleaned)
}
