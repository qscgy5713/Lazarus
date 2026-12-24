package check

import (
	"strings"
	"testing"
	"time"

	"lazarus/internal/config"
)

func int64ptr(v int64) *int64 { return &v }

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name       string
		value      int64
		check      config.Check
		wantPassed bool
	}{
		{
			name:       "min satisfied",
			value:      42,
			check:      config.Check{Min: int64ptr(1)},
			wantPassed: true,
		},
		{
			// The failure this whole tool exists for: schema restored, zero rows.
			name:       "min violated by an empty table",
			value:      0,
			check:      config.Check{Min: int64ptr(1)},
			wantPassed: false,
		},
		{
			name:       "min met exactly",
			value:      1,
			check:      config.Check{Min: int64ptr(1)},
			wantPassed: true,
		},
		{
			name:       "max satisfied",
			value:      5,
			check:      config.Check{Max: int64ptr(10)},
			wantPassed: true,
		},
		{
			name:       "max violated",
			value:      11,
			check:      config.Check{Max: int64ptr(10)},
			wantPassed: false,
		},
		{
			name:       "equal satisfied",
			value:      7,
			check:      config.Check{Equal: int64ptr(7)},
			wantPassed: true,
		},
		{
			name:       "equal violated",
			value:      6,
			check:      config.Check{Equal: int64ptr(7)},
			wantPassed: false,
		},
		{
			name:       "range satisfied",
			value:      5,
			check:      config.Check{Min: int64ptr(1), Max: int64ptr(10)},
			wantPassed: true,
		},
		{
			name:       "range violated at the bottom",
			value:      0,
			check:      config.Check{Min: int64ptr(1), Max: int64ptr(10)},
			wantPassed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			passed, reason := evaluate(tc.value, tc.check)
			if passed != tc.wantPassed {
				t.Errorf("evaluate(%d) passed = %v, want %v (reason: %s)", tc.value, passed, tc.wantPassed, reason)
			}
			if !passed && reason == "" {
				t.Error("a failed check must explain why")
			}
		})
	}
}

func TestParseScalar(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int64
		wantErr bool
	}{
		{name: "plain number", raw: "42", want: 42},
		{name: "padded by the client", raw: "\n 42 \n", want: 42},
		{name: "zero", raw: "0", want: 0},
		{
			name: "mysql password warning is ignored",
			raw:  "mysql: [Warning] Using a password on the command line interface can be insecure.\n17\n",
			want: 17,
		},
		{name: "empty output", raw: "", wantErr: true},
		{name: "not a number", raw: "users", wantErr: true},
		{name: "multiple rows", raw: "1\n2\n3", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseScalar(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseScalar(%q) error = nil, want an error", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseScalar(%q) error = %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseScalar(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseScalarErrorMentionsWhatItGot(t *testing.T) {
	_, err := parseScalar("users")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "users") {
		t.Errorf("error = %q, want it to quote the unexpected output", err)
	}
}

func TestEvaluatePattern(t *testing.T) {
	// Pattern match success
	passCheck := config.Check{Pattern: "^.+@test\\.local$"}
	passed, reason := evaluatePattern("user123@test.local\n", passCheck)
	if !passed {
		t.Errorf("expected pass, got fail: %s", reason)
	}

	// Pattern match failure
	failed, reason := evaluatePattern("user123@realcompany.com\n", passCheck)
	if failed {
		t.Errorf("expected fail for non-matching pattern, got passed")
	}
	if !strings.Contains(reason, "did not match expected pattern") {
		t.Errorf("unexpected failure reason: %s", reason)
	}

	// NotPattern (prohibited pattern) success (clean output)
	cleanCheck := config.Check{NotPattern: "^\\d{3}-\\d{2}-\\d{4}$"}
	passed, reason = evaluatePattern("REDACTED-SSN\n", cleanCheck)
	if !passed {
		t.Errorf("expected pass for non-matching prohibited pattern, got fail: %s", reason)
	}

	// NotPattern failure (leak detected)
	leaked, reason := evaluatePattern("123-45-6789\n", cleanCheck)
	if leaked {
		t.Errorf("expected fail when prohibited pattern matched")
	}
	if !strings.Contains(reason, "sanitization failed") {
		t.Errorf("expected reason to mention sanitization failed, got: %s", reason)
	}
}

func TestEvaluateString(t *testing.T) {
	expected := "e4d909c290d0fb1ca068ffaddf22cbd0"
	chk := config.Check{ExpectString: &expected}

	// Match success (with whitespace trimmed)
	passed, reason := evaluateString("  e4d909c290d0fb1ca068ffaddf22cbd0\n", chk)
	if !passed {
		t.Errorf("expected pass, got fail: %s", reason)
	}

	// Match failure
	passed, reason = evaluateString("wrong_checksum", chk)
	if passed {
		t.Error("expected fail on mismatched string, got pass")
	}
	if !strings.Contains(reason, "want exactly") {
		t.Errorf("unexpected failure reason: %s", reason)
	}
}

func TestParseTimestamp(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "RFC3339", raw: "2026-10-07T14:30:00Z", wantErr: false},
		{name: "SQL standard", raw: "2026-10-07 14:30:00", wantErr: false},
		{name: "Date only", raw: "2026-10-07", wantErr: false},
		{name: "Unix epoch seconds", raw: "1791350400", wantErr: false},
		{name: "Unix epoch millis", raw: "1791350400000", wantErr: false},
		{name: "Quoted timestamp", raw: `"2026-10-07 14:30:00"`, wantErr: false},
		{name: "Invalid text", raw: "not-a-timestamp", wantErr: true},
		{name: "Empty string", raw: "   ", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseTimestamp(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Errorf("ParseTimestamp(%q) error = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
		})
	}
}

func TestEvaluateRPO(t *testing.T) {
	now := time.Now().UTC()
	recent := now.Add(-10 * time.Minute).Format("2006-01-02 15:04:05")
	stale := now.Add(-48 * time.Hour).Format("2006-01-02 15:04:05")

	chk := config.Check{
		MaxRPO: 1 * time.Hour,
	}

	// 1. Recent timestamp: complies with RPO
	passed, lag, reason := EvaluateRPO(recent, chk)
	if !passed {
		t.Errorf("expected recent timestamp to pass RPO, got fail: %s", reason)
	}
	if lag < 9*time.Minute || lag > 11*time.Minute {
		t.Errorf("unexpected lag duration: %v", lag)
	}

	// 2. Stale timestamp: violates RPO
	passed, lag, reason = EvaluateRPO(stale, chk)
	if passed {
		t.Errorf("expected 48h stale timestamp to violate 1h RPO, but it passed")
	}
	if !strings.Contains(reason, "RPO exceeded") {
		t.Errorf("expected reason to mention 'RPO exceeded', got: %s", reason)
	}

	// 3. Invalid timestamp format: fails gracefully
	passed, _, reason = EvaluateRPO("garbage-time", chk)
	if passed {
		t.Errorf("expected invalid timestamp to fail")
	}
	if !strings.Contains(reason, "invalid timestamp") {
		t.Errorf("unexpected error message: %s", reason)
	}
}

func TestStripMySQLPasswordWarning(t *testing.T) {
	raw := "mysql: [Warning] Using a password on the command line interface can be insecure.\na,b,c\n"
	got := StripMySQLPasswordWarning(raw)
	if strings.TrimSpace(got) != "a,b,c" {
		t.Fatalf("got %q", got)
	}
	want := "a,b,c"
	if ok, reason := evaluateString(got, config.Check{ExpectString: &want}); !ok {
		t.Fatalf("expect_string should pass after stripping: %s", reason)
	}
	if out := StripMySQLPasswordWarning("plain"); out != "plain" {
		t.Fatalf("unrelated output changed: %q", out)
	}
}

func TestParseTimestampPostgresAndSubSecondEpochs(t *testing.T) {
	// Standard Postgres TIMESTAMPTZ with microseconds and two-digit offset.
	if _, err := ParseTimestamp("2026-10-07 15:04:05.123456+00"); err != nil {
		t.Fatalf("Postgres TIMESTAMPTZ parse failed: %v", err)
	}
	// Microseconds and nanoseconds must not turn into year 55000+.
	now := time.Now().UTC()
	gotMicro, err := ParseTimestamp("1791350400000000")
	if err != nil || gotMicro.Year() != 2026 {
		t.Fatalf("microsecond epoch = (%v, %v), want year 2026", gotMicro, err)
	}
	gotNano, err := ParseTimestamp("1791350400000000000")
	if err != nil || gotNano.Year() != 2026 {
		t.Fatalf("nanosecond epoch = (%v, %v), want year 2026", gotNano, err)
	}

	// Far-future timestamp must fail RPO rather than passing with lag=0.
	future := now.Add(24 * time.Hour).Format(time.RFC3339)
	if passed, _, _ := EvaluateRPO(future, config.Check{MaxRPO: time.Hour}); passed {
		t.Fatal("far-future timestamp passed RPO; want rejection")
	}

	// All-nil numeric check must fail closed.
	if passed, _ := evaluate(42, config.Check{}); passed {
		t.Fatal("Evaluate with no numeric expectations should fail closed")
	}
}

func TestEvaluateRPOTimezone(t *testing.T) {
	taipei, err := time.LoadLocation("Asia/Taipei")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	chk := config.Check{MaxRPO: 10 * time.Hour, Timezone: "Asia/Taipei"}
	local := func(ago time.Duration) string { return time.Now().Add(-ago).In(taipei).Format("2006-01-02 15:04:05") }

	if passed, lag, _ := EvaluateRPO(local(14*time.Hour), chk); passed || lag.Round(time.Hour) != 14*time.Hour {
		t.Errorf("14h-old local time: passed=%v lag=%s, want failure at 14h", passed, lag)
	}
	if passed, lag, reason := EvaluateRPO(local(time.Hour), chk); !passed || lag.Round(time.Hour) != time.Hour {
		t.Errorf("1h-old local time: passed=%v lag=%s (%s)", passed, lag, reason)
	}
	// An explicit offset wins over the configured zone.
	if passed, lag, _ := EvaluateRPO(time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), chk); !passed || lag.Round(time.Hour) != time.Hour {
		t.Errorf("explicit UTC offset: passed=%v lag=%s", passed, lag)
	}
	if _, _, reason := EvaluateRPO(local(time.Hour), config.Check{MaxRPO: time.Hour}); !strings.Contains(reason, "set timezone") {
		t.Errorf("reason = %q, want a hint about timezone", reason)
	}
}

func TestJudgeDetail(t *testing.T) {
	str := "v1.2"
	one := int64(1)
	for _, tc := range []struct {
		name, raw string
		c         config.Check
		passed    bool
		summary   string
	}{
		{"number", "42\n", config.Check{Min: &one}, true, "= 42"},
		{"string", "v1.2\n", config.Check{ExpectString: &str}, true, `= "v1.2"`},
		{"pattern", "苗栗縣\n", config.Check{Pattern: "苗栗"}, true, `= "苗栗縣"`},
		{"long pattern", strings.Repeat("字", 200), config.Check{Pattern: "字"}, true, `= "` + strings.Repeat("字", 80) + `"... (200 characters)`},
		{"not pattern", "x***@example.com", config.Check{NotPattern: "gmail"}, true, "no prohibited match"},
	} {
		var r Result
		r.Judge(tc.raw, tc.c)
		if r.Passed != tc.passed || r.Summary() != tc.summary {
			t.Errorf("%s: passed=%v summary=%s, want %s", tc.name, r.Passed, r.Summary(), tc.summary)
		}
	}
}

// The value a sanitization check finds is personal data; reports go to chat
// channels and dashboards.
func TestProhibitedOutputIsNeverShown(t *testing.T) {
	for _, c := range []config.Check{
		{NotPattern: "gmail"},
		{NotPattern: "gmail", Pattern: "^masked$"},
	} {
		var r Result
		r.Judge("alice@gmail.com", c)
		if r.Passed || strings.Contains(r.Reason+r.Summary(), "alice") {
			t.Errorf("%+v: passed=%v reason=%q summary=%q", c, r.Passed, r.Reason, r.Summary())
		}
	}
}
