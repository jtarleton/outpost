package main

import (
	"time"

	"github.com/jtarleton/outpost/internal/testkit"
)

func fakeStore() *testkit.Store {
	s := testkit.NewStore()
	s.Put("prod/db/site.sql.gz", time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC),
		testkit.Gzip("SET @@SESSION.SQL_LOG_BIN= 0;\nCREATE TABLE users (uid int);\nINSERT INTO users VALUES (1);\n"))
	return s
}
