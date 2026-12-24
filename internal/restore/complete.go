package restore

import (
	"bytes"
	"fmt"
	"io"
	"strings"
)

// dumpMarkers are the opening and closing comments a dump tool writes around
// its output. A dump cut off between two statements replays without any error,
// so the missing closing line is the only sign that data is gone.
var dumpMarkers = []struct{ header, footer string }{
	{"-- MySQL dump ", "-- Dump completed"},
	{"-- MariaDB dump ", "-- Dump completed"},
	{"-- PostgreSQL database dump", "-- PostgreSQL database dump complete"},
	{"-- PostgreSQL database cluster dump", "-- PostgreSQL database cluster dump complete"},
}

const maxMarkerLine = 128

// dumpScanner watches a dump stream for dumpMarkers. Dumps without a header
// (--compact, --skip-comments, hand-written SQL) are never reported.
type dumpScanner struct {
	line []byte // start of the current line, up to maxMarkerLine
	open map[string]string
}

func (s *dumpScanner) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := maxMarkerLine - len(s.line); room > 0 {
			s.line = append(s.line, chunk[:min(room, len(chunk))]...)
		}
		if i < 0 {
			break
		}
		s.endLine()
		p = p[i+1:]
	}
	return n, nil
}

func (s *dumpScanner) endLine() {
	if bytes.HasPrefix(s.line, []byte("-- ")) {
		line := strings.TrimRight(string(s.line), " \r")
		for _, m := range dumpMarkers {
			switch {
			case strings.HasPrefix(line, m.footer):
				delete(s.open, m.header)
			case line == m.header, strings.HasSuffix(m.header, " ") && strings.HasPrefix(line, m.header):
				if s.open == nil {
					s.open = map[string]string{}
				}
				s.open[m.header] = m.footer
			}
		}
	}
	s.line = s.line[:0]
}

// finish drains what the database client left unread, then reports a dump
// whose closing line never came.
func (s *dumpScanner) finish(rest io.Reader) error {
	if _, err := io.Copy(s, rest); err != nil {
		return fmt.Errorf("read backup: %w", err)
	}
	s.endLine()
	for _, m := range dumpMarkers {
		if footer, ok := s.open[m.header]; ok {
			return fmt.Errorf("the dump is incomplete: it has a %q header but no closing %q line, so it was cut off and later tables or rows may be missing",
				strings.TrimSpace(m.header), footer)
		}
	}
	return nil
}
