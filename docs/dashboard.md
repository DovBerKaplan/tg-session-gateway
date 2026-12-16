# Operator dashboard

A small, read-only web page built into both planes. It shows, at a glance:

- **Sessions** — state (`live`, `connecting`, `paused`, `draining`,
  `error`, `awaiting_login`), connection age, last error.
- **Active FloodWaits** — every chat / peer still serving a real
  Telegram `retry_after` / `FLOOD_WAIT`, plus a global egress pause,
  with seconds remaining (and, on the MTProto plane, the per-peer
  offence count that drives the adaptive backoff).
- **Queues** — unacked updates per session (MTProto: update queue +
  send-lane queue), oldest queued age, dropped/expired counts.
- **Two basic graphs** — queue depth per session and active FloodWaits
  per session over the last 30 minutes.

It is one embedded HTML file: no build step, no JS/CSS from a CDN, no
extra container. It works on an air-gapped network.

## Open it

| Plane | URL | Data source |
|---|---|---|
| Bot API gateway (`tggw botapi`) | `http://<host>:8080/admin/dashboard` | `GET /admin/status` |
| MTProto sidecar (`tggw mtproto`) | `http://<host>:8081/v1/admin/dashboard` | `GET /v1/admin/status` |

When `GW_ADMIN_PORT` splits the listeners, the dashboard lives on the
**admin** port only, next to `/admin/status` and `/metrics` — the public
API port answers 404. In Kubernetes that port is NetworkPolicy-blocked,
so use a port-forward:

```bash
# Bot API plane (Service <release>-admin)
kubectl -n <namespace> port-forward svc/<release>-admin 8081:8081
# then open http://localhost:8081/admin/dashboard

# MTProto plane (Service <release>-mtproto-admin)
kubectl -n <namespace> port-forward svc/<release>-mtproto-admin 8081:8081
# then open http://localhost:8081/v1/admin/dashboard
```

Type `GW_ADMIN_SECRET` into the **Admin secret** box and press
**Connect**. The page polls the status route every 5 s (2 s / 15 s /
60 s selectable).

## How it works / security

- The page itself contains no data and no secret, so `GET …/dashboard`
  needs no auth. Every number comes from the existing admin-authed
  status route, called with `Authorization: Bearer <secret>`.
- **Read-only:** the page never calls a write route (no pause, resume,
  drain or delete buttons). Use the admin API / runbook for actions.
- The secret is kept in the tab's `sessionStorage` (gone when the tab
  closes); **Forget** removes it at once. A wrong secret stops polling
  and shows the 401.
- Strict CSP (`default-src 'none'`, `connect-src 'self'`,
  `frame-ancestors 'none'`), `no-store`, `X-Frame-Options: DENY`.
  All server strings (aliases, errors) are inserted as text, never HTML.
- The fetch URL is relative (`status`), so it keeps working behind a
  reverse proxy that mounts the admin surface under a sub-path.
- Graph history lives in the browser tab only and resets on reload.
  For long-term history and alerting use Prometheus `/metrics`, the
  Grafana board in [`deploy/grafana`](../deploy/grafana/tggw-dashboard.json)
  and [alerting.md](alerting.md).

## Status fields it reads

Added for the dashboard (additive — existing fields are unchanged):

- Bot API: `bots[].buckets.flood_waits` — `[{chat_id, paused_for_s}]`,
  longest wait first. Only real 429 pauses; a merely drained token
  bucket is throttling, not a FloodWait, and is not listed.
- MTProto: `sessions[].rate` — the same guard snapshot the per-session
  `/v1/sessions/{alias}/health` route already returns
  (`peer_backoffs`, `egress_paused_for_s`, bucket counts).
