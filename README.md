# Outpost

Pull a remote Drupal environment's **database, code and files** into a local
DDEV project, with a safety snapshot first and an accurate record of what is
local afterwards. Dev-only: `outpostd` runs inside the DDEV web container and
must never run in a hosted environment.

Design: [docs/design.md](docs/design.md).

## Status

Phase 1 complete: config and validation, version probes, read-only
commands, DB pull with snapshot and undo, files, code, serve + SSE, and the
DDEV add-on (separate repo: `ddev-outpost`). Phase 2 is the Drupal module
dashboard over the HTTP API.

Releases: tag `vX.Y.Z`. goreleaser builds static linux/amd64 and
linux/arm64 binaries plus `checksums.txt`, which the add-on verifies.

    outpostd status [--json]            what's local, plus code/DB mismatch warnings
    outpostd sources [--json] [NAME]    latest backup, commit live then and now, distance from HEAD
    outpostd pull --from prod --db      snapshot → drop → stream-import → sanitize → drush deploy
    outpostd pull --from prod --files   proxy (stage_file_proxy) or incremental S3 sync
    outpostd pull --from prod --db --mode match
                                        also check out the commit live when the backup was taken
                                        (branch outpost/prod-<sha7>), then composer install
    outpostd undo [--code] / snapshots / history
    outpostd serve                      HTTP API + SSE (see docs/api.md)

A DB pull streams S3 → gunzip → SQL filter (GTID, SQL_LOG_BIN, DEFINER) →
mysql; no dump touches disk. Any failure between dropping the tables and
sanitizing restores the snapshot automatically, so no unsanitized rows are
left behind. A failed `drush deploy` leaves the site in maintenance mode.

Files, `strategy: proxy`, writes `sites/default/settings.outpost.php`, a
runtime `$config` override of the stage_file_proxy origin that
`config:import` can't revert. It is included from settings.local.php (the
include block is added once, idempotently), and stage_file_proxy is enabled.
Files, `strategy: sync`, downloads changed objects in parallel and skips
`styles/ css/ js/ php/`. Each file is written to a temp file and renamed,
S3 keys that would escape the files directory are refused, and local-only
files are never deleted.

    outpostd config validate [-f .outpost.yml]
    outpostd config schema > outpost.schema.json

`.outpost.yml` is committed and secret-free. The loader refuses anything that
looks like a credential (AWS keys, GitHub tokens, bearer values, URLs with
passwords) and never echoes the value back. AWS access is by profile name only.

## Layout

    cmd/outpostd        CLI + (later) daemon
    internal/config     load, defaults merge, strict decode, pure Validate
    internal/probe      which commit is live (now, and at a backup time)
    internal/backup     list (S3) and pick database backups
    internal/gitx       state, fetch, short-SHA resolution, ahead/behind
    internal/store      SQLite state at .ddev/outpost/state.db
    internal/files      settings.outpost.php rendering, include merging, sync planning and transfer
    internal/plan       pure pull planning and failure decisions (tested over every input)
    internal/sqlfilter  streaming mysqldump rewrite for Aurora → local
    internal/target     where a pull lands; target/ddev runs mysql/drush in the web container
    internal/lock       flock single-flight guard shared by CLI and daemon
    internal/events     SSE hub: monotonic ids, ring buffer, Last-Event-ID replay
    internal/api        HTTP: bearer auth, read-only tokens, CORS, JSON + SSE
    internal/ops        operations and read models shared by CLI and daemon
    schema              JSON Schema for .outpost.yml (embedded)

## Development

    go vet ./... && go test -race ./...
    go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

    # Integration tests need an S3-compatible server and MySQL 8 (CI runs both):
    docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=db \
      -e MYSQL_USER=db -e MYSQL_PASSWORD=db mysql:8.0
    docker run -d -p 9090:9090 adobe/s3mock
    OUTPOST_S3_ENDPOINT=http://127.0.0.1:9090 AWS_ACCESS_KEY_ID=test \
      AWS_SECRET_ACCESS_KEY=test AWS_REGION=us-east-1 \
      OUTPOST_TEST_MYSQL_HOST=127.0.0.1 go test -tags integration ./...

## License

Apache License 2.0; see [LICENSE](LICENSE). The Drupal dashboard module,
[Outpost](https://www.drupal.org/project/outpost), is GPL-2.0-or-later.
