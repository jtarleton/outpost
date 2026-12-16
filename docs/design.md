# Outpost — phase 1 design proposal (for review, no code yet)

Status: draft for review. Sections end with **Decide:** where I need a call.

---

## 0. Problems to flag before anything else

1. **This directory is the wrong home for the Go code.** `web/modules/contrib/` is
   composer-managed; a `composer install` can wipe it, and a drupal.org project
   can't ship a Go daemon. Proposed repos:
   - `outpost` (GitHub): Go daemon + CLI, goreleaser, JSON Schema. Suggest `~/Code/projects/outpost`.
   - `ddev-outpost` (GitHub): DDEV add-on. `ddev add-on get` needs `install.yaml` at the repo root, so it must be its own repo.
   - `outpost` (drupal.org): the phase 2 module. It only needs this directory then (and as `require-dev` it should live in `web/modules/custom` or come via composer).
2. **`mydrupal` isn't a WidgetCo stand-in.** It uses `docroot: web` and MariaDB 11.8, where WidgetCo uses `docroot/` and Aurora MySQL 8. That's fine as a generic test bed, and in fact it's useful for exercising the MariaDB-preflight path.
3. **MariaDB check: base it on the version, not just the flavor.** As far as I know, MariaDB 11.4.5+ accepts `utf8mb4_0900_ai_ci` as an alias of `utf8mb4_uca1400_ai_ci` (I'll verify before relying on it). Preflight should therefore test the actual collation with `SELECT 'a' COLLATE utf8mb4_0900_ai_ci` instead of string-matching "mariadb". If that probe fails, **refuse** rather than warn: the import would fail halfway through, after the tables are dropped. Offer `--allow-incompatible-db` and point at the snapshot.
4. **EventSource can't send an `Authorization` header.** Phase 1 SSE consumers are the CLI and curl, which can send it. The browser (phase 2) needs a short-lived token. Mint it now in phase 1: `POST /api/token` → `?token=` on `/events`, 5-minute TTL, scoped to read-only. Then the phase 2 design is already proven.
5. **The SSE stream needs replay to "survive the DB swap" properly.** A browser that reconnects mid-import has to catch up. Give each event a monotonically increasing `id:`, keep a ring buffer of the last ~1000 events, and honor `Last-Event-ID`. Stagecoach's hub drops events for slow consumers, which is fine there but not here.
6. **`--mode match` should pin to the SHA live *when the backup was taken*, not the SHA live now.** If prod deployed after last night's backup, "match" against live-now gives code that's newer than the DB. `drush deploy` then runs updates against prod data, which is exactly the drift we're trying to avoid. Rule: SHA-at-backup-time if it's known from deployments or a manifest; otherwise live-now with a warning. A flag overrides it: `--code-at live|backup`.
7. **Sanitize before `drush deploy`.** Deploy hooks and queue processing can run against unsanitized prod users (mail and webhooks). DDEV's Mailpit catches mail, but webhooks and APIs aren't covered. The order inside the DB step is: import → sanitize → deploy. `settings.outpost.php` also forces a null/Mailpit mail transport as belt and braces.
8. **On a failed sanitize, restore the snapshot instead of just dropping the tables.** Dropping leaves an empty local site. Restoring meets the same safety goal (no unsanitized prod rows remain) and leaves a working site. If the restore also fails, drop the tables and leave the site visibly broken.
9. **`drush sql:sanitize` only covers users, sessions and some contrib (webform via its own plugin).** Hence the `sanitize.script` hook: production sources should get a validation warning if no script is configured.
10. **Backup "time" is ambiguous.** S3 `LastModified` is when the upload finished; the dump started earlier. A deploy that lands mid-dump makes "SHA at backup time" uncertain. Rules:
    - Prefer a timestamp captured from the key regex (`(?P<ts>…)`), then the phase 3 manifest, then LastModified.
    - Flag an "ambiguous" pairing when a deployment falls within ±30 min of the backup time.
11. **GitHub Deployments ≠ ArgoCD sync time.** The deployment status says when Actions finished, not when Argo rolled pods. That lag is usually minutes. Treat the pairing with the same ±window and record the probe and confidence on the history row.
12. **A guard covering both CLI and daemon.** "CLI runs in-process when the daemon is down" means an in-memory single-flight isn't enough. Use `flock` on `.ddev/outpost/lock`, held by whichever process runs the op. The daemon still has its in-memory guard for fast 409s.
13. **The daemon dies on `ddev restart`.** Every step transition is written to SQLite before the step runs, the same as Stagecoach writing the Job name before submitting it. On startup, any op that isn't terminal is marked `interrupted`, and status offers `undo`. Nothing auto-resumes a half-import.
14. **Git and composer auth inside the container.** `git fetch` over SSH needs `ddev auth ssh`, and private composer repos need `auth.json`/`COMPOSER_AUTH`. Preflight checks `git ls-remote` up front so a code pull doesn't fail after the snapshot.
15. **`drop all tables` must include views** (Aurora dumps carry views with DEFINERs). Triggers and routines go with their tables or are dropped explicitly.
16. **Stream filter on huge lines.** Extended INSERT lines run to many MB, so `bufio.Scanner`'s default 64K limit would blow up. The filter uses `bufio.Reader` and inspects only each line's prefix: a line starting with `INSERT` passes through untouched with zero copies. DEFINER also appears inside `/*!50013 … */` and `/*!50017 … */` version comments, and the filter handles both. It also strips `SET @MYSQLDUMP_TEMP_LOG_BIN`.
17. **stage_file_proxy origin goes in as a `$config[...]` override, not into config storage.** Otherwise the next `config:import` (in the same `drush deploy`) reverts it.

---

## 1. Package layout (`outpost` repo)

```
cmd/outpostd/            main: cobra-free flag parsing like slipway; subcommands
internal/config/         load .outpost.yml, defaults, Validate() — pure; embeds schema
schema/outpost.schema.json   JSON Schema 2020-12 (also embedded, also published)
internal/plan/           PURE: Build(Request, Facts) -> Plan | Refusal; Next(state, outcome)
internal/probe/          Probe interface; http_json, github_deployments, k8s_image (stub)
                         LiveAt(deployments, t) — pure
internal/backup/         Backup lister interface; s3 driver; Select(list, rule) — pure
internal/sqlfilter/      io.Reader -> io.Reader: GTID / SQL_LOG_BIN / DEFINER — pure
internal/progress/       counting reader -> ratio, rate, ETA (pure math)
internal/target/         Target interface
internal/target/ddev/    exec, mysql import/dump, drush, paths, maintenance mode
internal/gitx/           fetch, rev-parse (ambiguity), rev-list counts, status, checkout
internal/files/          proxy settings writer, s3 incremental sync
internal/store/          SQLite + tiny forward migrations (adapted from slipway)
internal/ops/            operations; audit; flock guard; emits events; no transport
internal/events/         hub with ids + ring buffer + Last-Event-ID replay
internal/api/            HTTP: bearer auth, token minting, CORS, JSON + SSE
internal/client/         CLI -> daemon (falls back to in-process ops)
test/integration/        S3Mock + MySQL 8 via testcontainers-go (build tag `integration`)
```

The `Target` interface (phase 4 adds k8s without touching ops):

```go
type Target interface {
    Name() string
    Preflight(ctx) (Facts, error)           // DB flavor/version, collation probe, IS_DDEV
    Exec(ctx, Cmd) error                    // drush/composer/git, streaming output to a log sink
    DropAllTables(ctx) error                // tables + views
    Import(ctx, r io.Reader) error          // mysql client stdin
    Dump(ctx, w io.Writer) error            // mysqldump --single-transaction (no gzip; caller gzips)
    Paths() Paths                           // ProjectRoot, Docroot, FilesDir, SettingsDir, StateDir
    SetMaintenance(ctx, on bool) error
}
```

## 2. Config (`.outpost.yml`) — refined

Changes from the draft:

- Per-source `aws` block (profile and region), since prod and stage can live in different accounts.
- `db.key_pattern` with an optional `ts` group.
- `db.sanitize` defaults to `required` when `production: true`. Validation rejects `none` on a production source unless `allow_raw: true`.
- `db.sanitize_script`.
- `code.at`.
- `local.db.expect`.
- A `version` chain per source.
- The `defaults:` block is merged into each source to remove the copy-pasted stage block.

```yaml
version: 1
project: WidgetCoglobal-bsd-web
local:
  target: ddev
  docroot: docroot
  db: { expect: mysql:8.0 }            # preflight compares; warn/refuse per policy
  snapshots: { before_pull: true, keep: 5 }
  code: { checkout: branch, branch_prefix: outpost/ }   # branch | detached

defaults:                               # deep-merged into every source
  aws: { profile: outpost, region: us-east-1 }   # literal name; omit to use AWS_PROFILE
  code: { remote: origin, at: backup }  # backup | live
  db:
    driver: s3
    match: '\.sql\.gz$'
    key_pattern: '(?P<ts>\d{8}T?\d{6})' # optional; else LastModified
    pick: latest
  files: { strategy: proxy }

sources:
  prod:
    label: Production
    production: true                    # => sanitize: required, allow_raw: false
    db:
      bucket: outpost-dummy-bucket      # DUMMY — replace
      prefix: dummy/prod/db/            # DUMMY — replace
      sanitized_prefix: null            # preferred whenever set
      sanitize_script: scripts/outpost/sanitize.sh
    files: { origin: https://www.WidgetCoglobal.com }
    version:
      - driver: github_deployments
        repo: TODO/WidgetCoglobal-bsd-web
        environment: production
      - driver: http_json
        url: https://www.WidgetCoglobal.com/status
        json_path: checks.WidgetCo_build.status
        pattern: '^(?P<release>[^@]+)@(?P<sha>[0-9a-f]{6,40})$'
        auth: { header: Authorization, value_env: OUTPOST_PROD_STATUS_TOKEN }
  stage:
    label: Stage
    db: { bucket: outpost-dummy-bucket, prefix: dummy/stage/db/, sanitize: optional }  # DUMMY
    files: { origin: https://stage.WidgetCoglobal.com }
    version:
      - { driver: github_deployments, repo: TODO/WidgetCoglobal-bsd-web, environment: stage }
```

Validation (pure, table-tested):

- regexes compile, and `pattern` has a `sha` group
- `ts`, when present, is a group in `key_pattern`
- `bucket` and `prefix` are set for the s3 driver
- `strategy: sync` requires a `sync` block
- `proxy` requires `origin`
- `production` combined with `sanitize: none` requires `allow_raw`
- `*_env` values are names, never literal secrets (rejects anything with `Bearer `/`ghp_`)
- unknown keys are errors

## 3. Pull plan and state machine

### 3a. Planning (pure)

```go
type Request struct {
    Source string; DB, Files, Code bool; Mode Mode /*match|data-only*/
    BackupKey string; Yes, Stash, AllowIncompatibleDB bool; Actor string
}
type Facts struct {
    IsDDEV, AWSOK, GitRemoteOK, TreeDirty, DBCompatible, Interactive bool
    Source config.Source            // production, sanitize policy, sanitized_prefix, files strategy
    BackupResolved, ShaResolved, ShaAmbiguous bool
}
func Build(r Request, f Facts) (Plan, *Refusal)   // Plan = ordered []Step
```

Refusals are checked in order, and the first match wins with a stable code:

| code | when |
|---|---|
| `not_ddev` | `!IsDDEV` |
| `nothing_to_do` | no lane selected |
| `mode_conflict` | `Code && Mode==data-only` |
| `dirty_tree` | `Code && TreeDirty && !Stash` |
| `aws` | (`DB` or `files=sync`) and `!AWSOK` |
| `git_remote` | `Code && !GitRemoteOK` |
| `db_incompatible` | `DB && !DBCompatible && !AllowIncompatibleDB` |
| `no_backup` | `DB && !BackupResolved` |
| `sha_unknown` / `sha_ambiguous` | `Code` and the SHA can't be resolved uniquely |
| `raw_forbidden` | `DB && production && sanitize==none && !allow_raw` (also caught by config) |
| `confirm` | `production && !Yes && !Interactive` |

Steps, in a fixed order, including only the ones that apply:
`preflight → snapshot → [stash] → code_fetch → code_checkout → composer → maintenance_on → db_drop → db_import → sanitize → drush_deploy → maintenance_off → files → record`

`snapshot` is included iff (`DB` or `Code`) and `before_pull`. Code changes are destructive too, since `composer install` can break the site. A files-only pull with proxy takes no snapshot.

### 3b. Execution (pure decision, ops does I/O)

```
pending → running(step) → succeeded
                        ↘ failed(step)                    generic, snapshot available
                        ↘ needs_attention(drush_deploy)   maintenance mode left ON
                        ↘ rolled_back(sanitize)           snapshot auto-restored
                        ↘ interrupted                     found non-terminal at startup
refused (never ran)
```

`plan.Next(state, step, outcome) Decision{Action: Continue|Restore|HaltMaintenance|Finish, Next State}`, with `TestNextIsTotal` exercising every state × step × outcome the way `TestDecideIsTotal` does in Stagecoach:

- terminal states never act
- `Restore` only follows a sanitize failure
- every proposed transition is legal

`TestBuildIsTotal` walks the full boolean product of Request × Facts (~2^14, fast). It asserts:

- Build either refuses or returns steps in canonical order
- no `code_*` step appears in data-only mode
- `sanitize` is always present for a production DB pull without `sanitized_prefix`
- `snapshot` always precedes the first destructive step

Op names are deterministic: `pull-<source>-<lanes>-<sha256(backupKey|codeSha)[:8]>`, plus `-<n>` per repeat. A crash and retry therefore show up as the same name.

## 4. SQLite (`.ddev/outpost/state.db`)

```sql
ops       (id, name, kind, source, actor, request JSON, plan JSON, state, step,
           error, snapshot_id, started_at, finished_at)
op_steps  (op_id, seq, step, state, started_at, finished_at, detail JSON)
audit     (id, actor, action, target, detail JSON, at)                 -- as slipway
snapshots (id, path, bytes, op_id, git_head, created_at, deleted_at)
local_db  (singleton: source, backup_key, backup_time, backup_sha, sha_probe,
           sha_confidence, sanitized, op_id, at)
local_files (singleton: source, strategy, origin_or_prefix, op_id, at)
```

The `status` mismatch check is the pure function `mismatch(local_db.backup_sha, git HEAD, rev-list counts) []Warning`, which covers "DB from fd9f43, code at a1b2c3, 7 commits ahead". Undo restores the DB, and with `--code` it also returns to the snapshot's `git_head`.

## 5. HTTP API (port 8765 in-container; exposed on HTTPS 8766 by the DDEV router)

Auth is `Authorization: Bearer <.ddev/outpost/secret>`, or `?token=` (minted, read-only, 5 min) for `/events`. CORS allows only `https://<DDEV_HOSTNAME>` and its `:8766` origin. Every response is JSON with error shape `{error:{code,message}}`, and refusals return `409` with the refusal code.

| | |
|---|---|
| `GET /api/status` | `{git:{branch,head,dirty}, db:{source,backup_key,backup_time,backup_sha,confidence}, files:{…}, warnings:[{code,message}], running: op\|null}` |
| `GET /api/sources` | `[{name,label,production, latest_backup:{key,time,bytes}, live:{release,sha,probe}, distance:{ahead,behind}}]` |
| `GET /api/history?limit=` | ops with steps |
| `GET /api/snapshots` | `[{id,bytes,created_at,git_head,op}]` |
| `POST /api/pull` | body = Request (minus Actor, set from auth) → `202 {op:{id,name}}` or `409 {refusal}`; `?dry_run=1` returns the plan |
| `POST /api/undo` | `{snapshot_id?, code?:bool}` → 202 |
| `POST /api/token` | → `{token, expires_at}` |
| `GET /events` | SSE, `id:` monotonic, replay via `Last-Event-ID`; events: `hello` (full status), `op.started`, `op.step`, `op.progress {bytes,total,rate}`, `op.log {stream,line}` (redacted), `op.finished` |

Progress events are throttled to 4 per second. Log lines pass through a redactor that removes the secret, `AWS_*` values and anything token-shaped.

## 6. DDEV add-on (sketch)

- `install.yaml` downloads the goreleaser asset for `linux/$(uname -m)` into `.ddev/outpost/bin/` with checksum verification. It then generates the secret and writes `.ddev/outpost/.gitignore`.
- `config.outpost.yaml`:
  `web_extra_daemons: [{name: outpostd, command: "/var/www/html/.ddev/outpost/bin/outpostd serve --addr :8765", directory: /var/www/html}]`
  `web_extra_exposed_ports: [{name: outpost, container_port: 8765, http_port: 8765, https_port: 8766}]`
  I'll confirm the exact keys against the current DDEV docs at build time.
- `docker-compose.outpost.yaml` mounts `~/.aws:/home/.aws:ro` and passes `AWS_PROFILE`/`GITHUB_TOKEN` through from `.ddev/.env`.
- `commands/host/outpost` → `ddev exec outpostd "$@"`.

## 7. Testing

- **Pure, table-driven tests:** config validation, version parsing, `backup.Select`, `probe.LiveAt`, `sqlfilter` (including 10 MB lines and DEFINER inside version comments), `plan.Build` and `plan.Next` with totality and purity, `mismatch`, and the redactor.
- **Integration (`-tags integration`):** S3Mock + MySQL 8 through testcontainers. Covers streaming an Aurora-style fixture dump (GTID, DEFINER views), the progress ratio, snapshot → undo, and failed-sanitize → auto-restore.
- **Throwaway DDEV project in CI:** worth it, but **nightly and on release tags only**, via `ddev/github-action-setup-ddev`. It's the only thing that tests the add-on install, the daemon under `web_extra_daemons`, port exposure and both architectures. Per-PR CI stays on `go vet`, `staticcheck`, `go test -race ./...` and the integration suite.

## 8. Open questions (need answers before step 4, the DB pull)

1. **WidgetCo S3 bucket, prefix, key pattern, and whether the CronJob sanitizes.** *Deferred: config uses dummy values (`outpost-dummy-bucket`, `dummy/<env>/db/`, profile `outpost`) until real ones are supplied. Credentials never go in config — host `~/.aws` profile only.* There's no WidgetCo repo on this machine. In the k8s manifests repo, look at the backup CronJob: the `aws s3 cp` destination gives the bucket, prefix and key shape, and any `drush sql:sanitize` or `--ignore-table` in the command tells us about sanitizing. Commands to run:
   `kubectl -n <ns> get cronjob -o yaml | grep -nE 's3://|sanitize|mysqldump'`
   `aws s3 ls s3://<bucket>/<prefix> | tail`
   Also check `serviceAccountName` / IRSA role. A read-only role in the same account is the template for our IAM policy.
2. **`/status` auth.** My recommendation is to **make `github_deployments` the primary probe**. It's the only one that can answer "what was live at backup time", and it needs no change to the site. Keep `http_json` second, for once someone adds a bearer check to `/status` (or exposes a non-sensitive `/build.json`).
3. **Checkout mode.** I recommend a **branch** named `outpost/<env>-<sha7>`, force-moved on each pull and never pushed. Detached HEAD loses commits silently if someone makes a quick fix. Your original branch is recorded so `outpost undo --code` can return to it.
4. **WidgetCo core version and DB type:** please share the WidgetCo `composer.lock` core version and `.ddev/config.yaml`. The add-on's `ddev config --database=mysql:8.0` advice changes the DB server, which DDEV only allows on a fresh DB volume. Is a one-time `ddev delete` acceptable for WidgetCo devs?
5. **Where should the `outpost` Go repo live, and is `ddev-outpost` OK as a separate repo?** (See §0.1.)

Once these are answered I'll start build step 1: config + validation + schema.
