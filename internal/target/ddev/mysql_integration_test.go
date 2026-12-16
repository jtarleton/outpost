//go:build integration

package ddev

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/jtarleton/outpost/internal/sqlfilter"
)

// Needs a MySQL 8 server and the mysql/mysqldump clients:
//
//	docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=db \
//	  -e MYSQL_USER=db -e MYSQL_PASSWORD=db mysql:8.0
//	mysql -h127.0.0.1 -uroot -proot -e "GRANT ALL ON *.* TO 'db'@'%'"   # as DDEV does
//	OUTPOST_TEST_MYSQL_HOST=127.0.0.1 go test -tags integration ./internal/target/ddev
func mysqlTarget(t *testing.T) *DDEV {
	t.Helper()
	host := os.Getenv("OUTPOST_TEST_MYSQL_HOST")
	if host == "" {
		t.Skip("OUTPOST_TEST_MYSQL_HOST not set")
	}
	d := New(t.TempDir(), "web")
	d.Conn.Host = host
	if p := os.Getenv("OUTPOST_TEST_MYSQL_PORT"); p != "" {
		d.Conn.Port = p
	}
	if err := d.DropAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

// auroraDump mimics mysqldump 8 output from Aurora: GTID and SQL_LOG_BIN
// lines that need SUPER, and DEFINERs naming a user that doesn't exist here.
const auroraDump = `-- MySQL dump 10.13
SET @MYSQLDUMP_TEMP_LOG_BIN = @@SESSION.SQL_LOG_BIN;
SET @@SESSION.SQL_LOG_BIN= 0;
SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ '3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5,
4e11fa47-71ca-11e1-9e33-c80aa9429562:1-9';
/*!40101 SET NAMES utf8mb4 */;
CREATE TABLE ` + "`users`" + ` (
  ` + "`uid`" + ` int NOT NULL,
  ` + "`mail`" + ` varchar(254) COLLATE utf8mb4_0900_ai_ci DEFAULT NULL,
  PRIMARY KEY (` + "`uid`" + `)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT INTO ` + "`users`" + ` VALUES (1,'DEFINER=` + "`x`@`y`" + `'),(2,'b@example.com');
DELIMITER ;;
/*!50003 CREATE*/ /*!50017 DEFINER=` + "`aurora_admin`@`%`" + `*/ /*!50003 TRIGGER ` + "`users_bi`" + ` BEFORE INSERT ON ` + "`users`" + ` FOR EACH ROW SET NEW.uid = NEW.uid */;;
DELIMITER ;
/*!50001 CREATE ALGORITHM=UNDEFINED */
/*!50013 DEFINER=` + "`aurora_admin`@`%`" + ` SQL SECURITY DEFINER */
/*!50001 VIEW ` + "`user_mails`" + ` AS select ` + "`users`.`mail`" + ` AS ` + "`mail`" + ` from ` + "`users`" + ` */;
DELIMITER ;;
CREATE DEFINER=` + "`aurora_admin`@`%`" + ` PROCEDURE ` + "`noop`" + `()
BEGIN
  SELECT 1;
END ;;
DELIMITER ;
SET @@SESSION.SQL_LOG_BIN = @MYSQLDUMP_TEMP_LOG_BIN;
`

func importFiltered(t *testing.T, d *DDEV, sql string) {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		_, err := sqlfilter.Copy(pw, strings.NewReader(sql))
		pw.CloseWithError(err)
	}()
	if err := d.Import(context.Background(), pr); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLAuroraDumpRoundTrip(t *testing.T) {
	ctx := context.Background()
	d := mysqlTarget(t)

	info, err := d.DBInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Flavor != "mysql" || !info.CollationOK {
		t.Fatalf("info = %+v", info)
	}

	// Unfiltered, the dump fails (GTID needs SUPER; DEFINER user unknown).
	if err := d.Import(ctx, strings.NewReader(auroraDump)); err == nil {
		t.Log("note: unfiltered import succeeded (server allows it); filter still exercised below")
	}
	if err := d.DropAll(ctx); err != nil {
		t.Fatal(err)
	}

	importFiltered(t, d, auroraDump)
	rows, err := d.query(ctx, "SELECT COUNT(*) FROM user_mails")
	if err != nil || rows[0][0] != "2" {
		t.Fatalf("view rows: %v %v", rows, err)
	}
	rows, _ = d.query(ctx, "SELECT mail FROM users WHERE uid = 1")
	if rows[0][0] != "DEFINER=`x`@`y`" {
		t.Fatalf("data was rewritten: %q", rows[0][0])
	}

	// Snapshot and restore round-trip.
	var dump bytes.Buffer
	if err := d.Dump(ctx, &dump); err != nil {
		t.Fatal(err)
	}
	if err := d.DropAll(ctx); err != nil {
		t.Fatal(err)
	}
	objs, _ := d.query(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()")
	routines, _ := d.query(ctx, "SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = DATABASE()")
	if objs[0][0] != "0" || routines[0][0] != "0" {
		t.Fatalf("DropAll left %s tables/views and %s routines", objs[0][0], routines[0][0])
	}
	importFiltered(t, d, dump.String())
	rows, _ = d.query(ctx, "SELECT COUNT(*) FROM users")
	if rows[0][0] != "2" {
		t.Fatalf("restore lost rows: %v", rows)
	}
}
