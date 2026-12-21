# outpostd HTTP API

`outpostd serve` listens on `:8765` inside the web container; the DDEV
add-on exposes it on `https://<project>.ddev.site:8766`.

## Auth

- `Authorization: Bearer <secret>`, where the secret is in
  `.ddev/outpost/secret` (generated at 0600 on first start; never logged).
- `/events` also accepts `?token=` from `POST /api/token`. These tokens are
  read-only, last 5 minutes and work for `/events` only, because EventSource
  can't send headers.
- CORS admits only `https://$DDEV_HOSTNAME` and `https://$DDEV_HOSTNAME:8766`.
  Any other `Origin` gets a 403.

A bearer-authenticated caller may send `X-Outpost-Actor: <name>` (letters,
digits and `_.@:+-`, up to 64 characters). The op's actor is then
`api/<name>` instead of `api`. The Drupal dashboard sends `drupal:<username>`.

Errors are JSON: `{"error": {"code": "...", "message": "..."}}`. A refused
operation returns **409**, with the refusal code as `error.code` and the full
refusal under `refusal`. Nothing has changed when you get a 409.

## Endpoints

| Method and path | Body / query | Response |
|---|---|---|
| `GET /api/status` | | local code, DB and files provenance, warnings, running op |
| `GET /api/sources` | `?name=`, `?fetch=1` | per source: latest backup, live commit, distance |
| `GET /api/history` | `?limit=1..500` (default 20) | ops with their steps |
| `GET /api/snapshots` | | restorable DB snapshots |
| `POST /api/pull` | `{"source","db","files","code","mode","backup_key","sha","sanitize","stash","allow_incompatible_db","yes"}` | `202 {"op":{id,name,kind,source,actor}}`, or 409 |
| `POST /api/pull?dry_run=1` | same | `200` preview: plan or refusal, backup, commit, notes |
| `POST /api/undo` | `{"snapshot_id"?, "code"?, "yes"}` | 202, 409, or 404 `nothing_to_undo` |
| `POST /api/token` | | `{"token","expires_at","scope":"events:read"}` |
| `GET /events` | `Last-Event-ID` header or `?last_event_id=` | SSE |

An operation started over HTTP keeps running after the 202. If the daemon
stops mid-import, the pull rolls back before it exits.

### Live Relay

When the DDEV web container has `LIVE_RELAY_PUBLISH_KEY`, outpostd sends the
same `op.*` events to the Live Relay sidecar at `http://live-relay:8090/publish`.
The events use the private `outpost:events` channel. The Drupal dashboard
can discover the transport from `event_transport: "live_relay"` in
`GET /api/status`. Both the command API and the `/events` stream remain
available for clients using the original protocol.

Set `OUTPOST_LIVE_RELAY_URL` in the web container to override the hub URL or
set it to `off` to disable forwarding. The URL can point at the hub root or
`/publish`. Plain HTTP is accepted for the DDEV service and loopback. Use a
private hub for this project because the channel contains operation logs.
Forwarding runs in the background and batches queued events during bursts.
If its queue fills or a publish fails, outpostd logs the missed delivery and
continues the operation.

## Events

Each event has a monotonically increasing `id:`, and the last 1000 events
are kept. Reconnecting with `Last-Event-ID` replays exactly what you missed.

| Event | Data |
|---|---|
| `hello` | `{last_id, gap, status}`, with no id. Sent to new clients, and when the requested id has been evicted (`gap: true`); refetch state then |
| `op.started` | `{id, name, kind, source, actor}` |
| `op.step` | `{op, seq, step, state: running\|succeeded\|failed, error?, ms?}` |
| `op.progress` | `{op, step, bytes, total}`, at most 4 per second |
| `op.log` | `{op, line}`, with secrets redacted |
| `op.note` | string |
| `op.finished` | the op, with its steps |

A client that falls more than 256 events behind is disconnected rather
than skipped. Its EventSource reconnects and replays from the ring.

    TOKEN=$(curl -s -H "Authorization: Bearer $(cat .ddev/outpost/secret)" -X POST localhost:8765/api/token | jq -r .token)
    curl -N "localhost:8765/events?token=$TOKEN"
