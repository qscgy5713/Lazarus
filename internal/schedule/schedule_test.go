package schedule

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	base := time.Date(2026, 10, 7, 16, 30, 45, 0, time.UTC) // Wednesday
	cases := []struct {
		expr string
		want time.Time
	}{
		{"0 4 * * *", time.Date(2026, 10, 8, 4, 0, 0, 0, time.UTC)},
		{"@daily", time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)},
		{"@hourly", time.Date(2026, 10, 7, 17, 0, 0, 0, time.UTC)},
		{"*/15 * * * *", time.Date(2026, 10, 7, 16, 45, 0, 0, time.UTC)},
		{"31 16 * * *", time.Date(2026, 10, 7, 16, 31, 0, 0, time.UTC)},
		{"30 16 * * *", time.Date(2026, 10, 8, 16, 30, 0, 0, time.UTC)}, // strictly after
		{"0 9 * * mon-fri", time.Date(2026, 10, 8, 9, 0, 0, 0, time.UTC)},
		{"0 0 * * 0", time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)},
		{"0 0 * * 7", time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)},
		{"0 3 1 * *", time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)},
		{"0 0 1 jan *", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"0 2 5,20 * *", time.Date(2026, 10, 20, 2, 0, 0, 0, time.UTC)},
		// dom and dow both restricted: either matches (Friday the 9th wins).
		{"0 0 13 * 5", time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)},
		{"0 0 29 2 *", time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.expr, err)
		}
		if got := s.Next(base); !got.Equal(c.want) {
			t.Errorf("Next(%q) = %s, want %s", c.expr, got, c.want)
		}
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "*/0 * * * *", "5-1 * * * *", "x * * * *", "* * * * 8"} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", expr)
		}
	}
}

func TestNextImpossibleDate(t *testing.T) {
	s, err := Parse("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Next(time.Now()); !got.IsZero() {
		t.Errorf("Feb 30 should never match, got %s", got)
	}
}

func TestParseSundayEndRangeAndStepOne(t *testing.T) {
	for _, expr := range []string{"0 4 * * mon-sun", "0 4 * * fri-sun"} {
		if _, err := Parse(expr); err != nil {
			t.Errorf("Parse(%q) unexpected error: %v", expr, err)
		}
	}
	s, err := Parse("5/1 * * * *")
	if err != nil {
		t.Fatalf("Parse(5/1) error: %v", err)
	}
	base := time.Date(2026, 10, 7, 10, 5, 0, 0, time.UTC)
	if got := s.Next(base); got.Minute() != 6 {
		t.Errorf("5/1 next minute after :05 = %d, want 6", got.Minute())
	}
}

// Hours (or midnights) skipped by daylight saving used to trap Next in an
// endless loop, silently stopping the daemon.
func TestNextCrossesDaylightSaving(t *testing.T) {
	for _, zone := range []string{"America/New_York", "America/Santiago", "America/Havana", "Europe/Berlin", "Australia/Lord_Howe", "Asia/Taipei"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Skipf("no tzdata: %v", err)
		}
		for expr, minRuns := range map[string]int{"0 4 * * *": 365, "30 2 * * *": 364, "0 0 * * *": 364, "0 12 * * 1": 52, "0 6 1 * *": 11} {
			s, err := Parse(expr)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan int, 1)
			go func() {
				runs := 0
				cur := time.Date(2025, 12, 31, 23, 59, 0, 0, loc)
				for {
					next := s.Next(cur)
					if !next.After(cur) || next.Year() > 2026 {
						break
					}
					cur = next
					runs++
				}
				done <- runs
			}()
			select {
			case runs := <-done:
				if runs < minRuns || runs > 367 {
					t.Errorf("%s %q: %d runs in 2026, want at least %d", zone, expr, runs, minRuns)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s %q: Next never returned", zone, expr)
			}
		}
	}
}
