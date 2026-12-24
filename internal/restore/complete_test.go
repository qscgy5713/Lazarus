package restore

import (
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"lazarus/internal/sandbox"
)

func TestDumpScanner(t *testing.T) {
	const (
		my   = "-- MySQL dump 10.13  Distrib 8.0.36\n--\nCREATE TABLE a (x int);\n"
		myOK = "-- Dump completed on 2026-12-24 10:00:00\n"
		pg   = "--\n-- PostgreSQL database dump\n--\n\\restrict abc\nCREATE TABLE a (x int);\n"
		pgOK = "--\n-- PostgreSQL database dump complete\n--\n\n\\unrestrict abc\n"
		pgA  = "--\n-- PostgreSQL database cluster dump\n--\n"
	)
	for _, tc := range []struct {
		name, dump string
		ok         bool
	}{
		{"mysqldump", my + myOK, true},
		{"mysqldump cut", my, false},
		{"mysqldump cut inside the closing line", my + "-- Dump comp", false},
		{"--skip-dump-date without final newline", my + "-- Dump completed", true},
		{"CRLF", strings.ReplaceAll(my+myOK, "\n", "\r\n"), true},
		{"MariaDB with sandbox line", "/*M!999999\\- enable the sandbox mode */ \n-- MariaDB dump 10.19\nSELECT 1;\n" + myOK, true},
		{"MariaDB cut", "/*M!999999\\- enable the sandbox mode */ \n-- MariaDB dump 10.19\nSELECT 1;\n", false},
		{"no comments (--compact)", "CREATE TABLE a (x int);\n", true},
		{"empty", "", true},
		{"statements around the dump", "CREATE DATABASE s;\nUSE s;\n" + my + myOK + "SET FOREIGN_KEY_CHECKS=1;\n", true},
		{"two dumps, second cut", my + myOK + my, false},
		{"header text inside data", "INSERT INTO t VALUES ('\\n-- MySQL dump 10.13');\n", true},
		{"pg_dump", pg + pgOK, true},
		{"pg_dump cut", pg, false},
		{"pg_dumpall", pgA + pg + pgOK + pg + pgOK + "-- PostgreSQL database cluster dump complete\n", true},
		{"pg_dumpall cut between databases", pgA + pg + pgOK, false},
	} {
		// Feed it in tiny pieces too: markers must survive chunk boundaries.
		for _, r := range []io.Reader{strings.NewReader(tc.dump), iotest.OneByteReader(strings.NewReader(tc.dump))} {
			if err := (&dumpScanner{}).finish(r); (err == nil) != tc.ok {
				t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
			}
		}
	}
}

func TestScanDefiners(t *testing.T) {
	dump := "INSERT INTO `t` VALUES ('DEFINER=`data`@`x`');\n" +
		"/*!50013 DEFINER=`app`@`10.0.0.1` SQL SECURITY DEFINER */\n" +
		"/*!50003 CREATE*/ /*!50017 DEFINER=`o'b``x`@`%`*/ /*!50003 TRIGGER t BEFORE INSERT ON a FOR EACH ROW SET @a=1 */;;\n" +
		"CREATE DEFINER = 'plain'@localhost VIEW v AS SELECT 1;\n" +
		"CREATE DEFINER=`mysql.sys`@`localhost` VIEW w AS SELECT 1;\n" +
		"CREATE DEFINER=`app`@`10.0.0.1` PROCEDURE p() SELECT 1;"
	want := []mysqlAccount{{"app", "10.0.0.1"}, {"o'b`x", "%"}, {"plain", "localhost"}}
	if got, flushes := scanDefiners(strings.NewReader(dump)); flushes || !reflect.DeepEqual(got, want) {
		t.Errorf("scanDefiners = %q, want %q", got, want)
	}
	got, flushes := scanDefiners(strings.NewReader("CREATE USER `app`@`10.0.0.1`, `plain`@`localhost`;\n" + dump + "\n/*! FLUSH PRIVILEGES */;\n"))
	if !flushes || !reflect.DeepEqual(got, want[1:2]) {
		t.Errorf("dump creating its own users: got %q (flushes=%v), want only %q", got, flushes, want[1:2])
	}
}

func TestDefinerSQLEscapesNames(t *testing.T) {
	got := definerSQL([]mysqlAccount{{`a'; DROP DATABASE x; -- \`, "%"}}, "pw")
	want := `'a''; DROP DATABASE x; -- \\'@'%'`
	if !strings.Contains(got, "CREATE USER IF NOT EXISTS "+want+" ") || !strings.Contains(got, "TO "+want+";") {
		t.Errorf("definerSQL = %s", got)
	}
}

func TestChooseDatabase(t *testing.T) {
	def := sandbox.DBName()
	for _, tc := range []struct {
		name       string
		found      []string
		want       string
		db         string
		hint, fail bool
	}{
		{"ordinary dump", []string{def}, "", def, false, false},
		{"--databases with one", []string{"shop"}, "", "shop", false, false},
		{"several, not configured", []string{"crm", "shop"}, "", def, true, false},
		{"several, configured", []string{"crm", "shop"}, "shop", "shop", false, false},
		{"default wins over others", []string{def, "shop"}, "", def, false, false},
		{"configured one missing", []string{"crm"}, "shop", "", false, true},
		{"nothing restored", nil, "", "", false, true},
	} {
		db, hint, err := chooseDatabase(tc.found, tc.want)
		if db != tc.db || (hint != "") != tc.hint || (err != nil) != tc.fail {
			t.Errorf("%s: got %q, hint %q, err %v", tc.name, db, hint, err)
		}
	}
}
