package sqlfilter

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func run(t *testing.T, in string) (string, Stats) {
	t.Helper()
	var out bytes.Buffer
	st, err := Copy(&out, strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	return out.String(), st
}

func TestFilter(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain ddl untouched",
			"CREATE TABLE `node` (\n  `nid` int NOT NULL\n);\n",
			"CREATE TABLE `node` (\n  `nid` int NOT NULL\n);\n"},
		{"gtid single line",
			"SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ '3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5';\nSELECT 1;\n",
			"SELECT 1;\n"},
		{"gtid multi line",
			"SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ '3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5,\n4e11fa47-71ca-11e1-9e33-c80aa9429562:1-9,\n5e11fa47-71ca-11e1-9e33-c80aa9429562:1-2';\nSELECT 1;\n",
			"SELECT 1;\n"},
		{"gtid lowercase",
			"set @@global.gtid_purged='x:1';\nSELECT 1;\n",
			"SELECT 1;\n"},
		{"mysqldump --databases header",
			"CREATE DATABASE /*!32312 IF NOT EXISTS*/ `d8tarlejh` /*!40100 DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci */;\n\nUSE `d8tarlejh`;\n\nCREATE TABLE `node` (`nid` int);\n",
			"\n\nCREATE TABLE `node` (`nid` int);\n"},
		{"add-drop-database",
			"/*!40000 DROP DATABASE IF EXISTS `site`*/;\nCREATE SCHEMA site;\nUSE site;\nSELECT 1;\n",
			"SELECT 1;\n"},
		{"use of the same database again is dropped",
			"USE `site`;\nSELECT 1;\nUSE `site`;\nSELECT 2;\n",
			"SELECT 1;\nSELECT 2;\n"},
		{"data mentioning USE is untouched",
			"INSERT INTO `t` VALUES ('USE `other`;'),('CREATE DATABASE x;');\n",
			"INSERT INTO `t` VALUES ('USE `other`;'),('CREATE DATABASE x;');\n"},
		{"users table is not a USE statement",
			"CREATE TABLE `users` (`uid` int);\n",
			"CREATE TABLE `users` (`uid` int);\n"},
		{"sql_log_bin save, set, restore",
			"SET @MYSQLDUMP_TEMP_LOG_BIN = @@SESSION.SQL_LOG_BIN;\nSET @@SESSION.SQL_LOG_BIN= 0;\nSELECT 1;\nSET @@SESSION.SQL_LOG_BIN = @MYSQLDUMP_TEMP_LOG_BIN;\n",
			"SELECT 1;\n"},
		{"view definer in version comment",
			"/*!50013 DEFINER=`aurora_admin`@`%` SQL SECURITY DEFINER */\n",
			"/*!50013 SQL SECURITY DEFINER */\n"},
		{"view create with algorithm",
			"/*!50001 CREATE ALGORITHM=UNDEFINED */\n/*!50013 DEFINER=`admin`@`10.0.%` SQL SECURITY DEFINER */\n/*!50001 VIEW `v` AS select 1 AS `1` */;\n",
			"/*!50001 CREATE ALGORITHM=UNDEFINED */\n/*!50013 SQL SECURITY DEFINER */\n/*!50001 VIEW `v` AS select 1 AS `1` */;\n"},
		{"trigger definer comment collapses",
			"/*!50003 CREATE*/ /*!50017 DEFINER=`admin`@`%`*/ /*!50003 TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1 */;;\n",
			"/*!50003 CREATE*/ /*!50003 TRIGGER `t` BEFORE INSERT ON `x` FOR EACH ROW SET NEW.a = 1 */;;\n"},
		{"routine definer bare",
			"CREATE DEFINER=`admin`@`localhost` PROCEDURE `p`()\nBEGIN END;;\n",
			"CREATE PROCEDURE `p`()\nBEGIN END;;\n"},
		{"single-quoted and unquoted definers",
			"CREATE DEFINER='admin'@'%' FUNCTION f() RETURNS INT RETURN 1;\nCREATE DEFINER=admin@localhost FUNCTION g() RETURNS INT RETURN 1;\n",
			"CREATE FUNCTION f() RETURNS INT RETURN 1;\nCREATE FUNCTION g() RETURNS INT RETURN 1;\n"},
		{"current_user definer",
			"CREATE DEFINER=CURRENT_USER() VIEW v AS SELECT 1;\nCREATE DEFINER = CURRENT_USER VIEW w AS SELECT 1;\n",
			"CREATE VIEW v AS SELECT 1;\nCREATE VIEW w AS SELECT 1;\n"},
		{"data containing DEFINER is untouched",
			"INSERT INTO `node__body` VALUES (1,'CREATE DEFINER=`x`@`y` VIEW','SET @@GLOBAL.GTID_PURGED=1;');\n",
			"INSERT INTO `node__body` VALUES (1,'CREATE DEFINER=`x`@`y` VIEW','SET @@GLOBAL.GTID_PURGED=1;');\n"},
		{"replace data untouched",
			"REPLACE INTO `t` VALUES ('DEFINER=`a`@`b`');\n",
			"REPLACE INTO `t` VALUES ('DEFINER=`a`@`b`');\n"},
		{"crlf line endings",
			"SET @@SESSION.SQL_LOG_BIN= 0;\r\nSELECT 1;\r\n",
			"SELECT 1;\r\n"},
		{"no trailing newline",
			"SELECT 1;\nCREATE DEFINER=`a`@`b` VIEW v AS SELECT 1;",
			"SELECT 1;\nCREATE VIEW v AS SELECT 1;"},
		{"sql security definer alone untouched",
			"/*!50001 SQL SECURITY DEFINER */\n",
			"/*!50001 SQL SECURITY DEFINER */\n"},
		{"empty input", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _ := run(t, c.in)
			if got != c.want {
				t.Fatalf("got\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

func TestStats(t *testing.T) {
	in := "SET @@SESSION.SQL_LOG_BIN= 0;\n" +
		"SET @@GLOBAL.GTID_PURGED='a:1,\nb:2';\n" +
		"CREATE DEFINER=`a`@`b` VIEW v AS SELECT 1;\n" +
		"/*!50003 CREATE*/ /*!50017 DEFINER=`a`@`%`*/ /*!50003 TRIGGER t */;;\n" +
		"INSERT INTO x VALUES (1);\n"
	out, st := run(t, in)
	if st.StatementsDropped != 2 || st.DefinersRemoved != 2 || st.Lines != 6 {
		t.Fatalf("stats = %+v", st)
	}
	if st.Bytes != int64(len(out)) {
		t.Fatalf("bytes %d, output %d", st.Bytes, len(out))
	}
}

// TestHugeInsertLineStreams checks a 40 MiB extended INSERT passes through
// byte-for-byte (larger than the read buffer and the statement cap), and the
// lines around it are still filtered.
func TestHugeInsertLineStreams(t *testing.T) {
	big := "INSERT INTO `cache_render` VALUES ('" + strings.Repeat("DEFINER=`x`@`y` ", 40<<20/16) + "');\n"
	in := "SET @@SESSION.SQL_LOG_BIN= 0;\n" + big + "CREATE DEFINER=`a`@`b` VIEW v AS SELECT 1;\n"
	got, st := run(t, in)
	want := big + "CREATE VIEW v AS SELECT 1;\n"
	if got != want {
		t.Fatalf("output differs (len %d vs %d)", len(got), len(want))
	}
	if st.DefinersRemoved != 1 || st.StatementsDropped != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

// TestHugeNonDataLine: an over-cap DDL line is passed through rather than
// buffered without limit.
func TestHugeNonDataLine(t *testing.T) {
	big := "-- " + strings.Repeat("x", maxStatementLine+readBuf) + "\nSELECT 1;\n"
	got, _ := run(t, big)
	if got != big {
		t.Fatal("long comment line was altered")
	}
}

// TestChunkBoundaries feeds the input one byte at a time: results must not
// depend on how reads are split.
func TestChunkBoundaries(t *testing.T) {
	in := "SET @@GLOBAL.GTID_PURGED='a:1,\nb:2';\nCREATE DEFINER=`a`@`b` VIEW v AS SELECT 1;\nINSERT INTO x VALUES ('DEFINER=`a`@`b`');\n"
	var whole, bytewise bytes.Buffer
	if _, err := Copy(&whole, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(&bytewise, iotest.OneByteReader(strings.NewReader(in))); err != nil {
		t.Fatal(err)
	}
	if whole.String() != bytewise.String() {
		t.Fatalf("split reads changed output:\n%q\n%q", whole.String(), bytewise.String())
	}
}

func TestReadError(t *testing.T) {
	boom := errors.New("connection reset")
	_, err := Copy(io.Discard, io.MultiReader(strings.NewReader("SELECT 1;\n"), iotest.ErrReader(boom)))
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteError(t *testing.T) {
	_, err := Copy(failWriter{}, strings.NewReader("SELECT 1;\n"))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("got %v", err)
	}
}

func TestSourceDatabase(t *testing.T) {
	_, st := run(t, "CREATE DATABASE `d8tarlejh`;\nUSE `d8tarlejh`;\nSELECT 1;\n")
	if st.SourceDatabase != "d8tarlejh" || st.StatementsDropped != 2 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestMultipleDatabasesRefused(t *testing.T) {
	var out bytes.Buffer
	_, err := Copy(&out, strings.NewReader("USE `site`;\nSELECT 1;\nUSE `mysql`;\nSELECT 2;\n"))
	if !errors.Is(err, ErrMultipleDatabases) || !strings.Contains(err.Error(), "site, then mysql") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(out.String(), "SELECT 2") {
		t.Fatalf("wrote past the second USE: %q", out.String())
	}
}
