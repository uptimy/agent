# Configuration

Environment variables set how the agent runs, its secrets, and (optionally) monitors, alert channels, maintenance windows and the status page as code. Everything else, including Uptimy alerting, is set in the UI and kept in the agent's database.

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port |
| `DATA_DIR` | `./data` (`/data` in the image) | Where the SQLite database lives |
| `ADMIN_USERNAME` | `admin` | Username of the default admin created on first start |
| `ADMIN_PASSWORD` | – | That admin's password (min 8 chars). If unset, a random one is printed in the log on first start and must be changed at first sign-in. Setting it later resets the password, which is also how you recover a lost admin login |
| `MONITORS_FILE` | – | Path to a YAML file of monitors, alert channels, maintenance windows and the status page |
| `MONITORS_YAML` | – | The YAML itself, for platforms where mounting files is awkward |
| `KUBERNETES_DISCOVERY` | `true` | Create monitors for resources labeled `upti.my/monitor: "true"` (see [Auto-discovery](kubernetes.md#auto-discovery)). Only applies inside a cluster |
| `RETENTION_DAYS` | `30` | How long every check result, heartbeat run, event and alert is kept. A monitor's current status is kept however old |
| `HISTORY_DAYS` | `400` | How long each monitor's daily history is kept: one row a day with its uptime (or on-time rate) and response times (p50, p95, p99, max). Uptime over 7, 30 and 90 days, the status page's bars and the 30d and 90d charts come from it, so they stay exact past `RETENTION_DAYS`. At least 90 |
| `SNAPSHOT_EVERY` | – (off) | Take a snapshot of the database this often (`6h`; at least `10m`) into `DATA_DIR/snapshots`. See [Backups](backups.md) |
| `SNAPSHOT_KEEP` | `4` | How many snapshots to keep |
| `S3_ENDPOINT`, `S3_REGION`, `S3_BUCKET`, `S3_PREFIX`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | – | Upload each snapshot to an S3-compatible bucket. See [Backups](backups.md#upload-to-s3) |
| `TRUSTED_PROXIES` | `private` | Proxies whose `X-Forwarded-For` and `X-Forwarded-Proto` headers are believed: who signed in (for the sign-in rate limit) and whether they used HTTPS (for Secure cookies). Comma-separated addresses and ranges (`10.0.0.0/8, 192.0.2.1`), `private` for loopback and private networks (where an Ingress, Railway's edge or a local proxy connects from), or `none` |
| `AGENT_NAME` | hostname | How this agent is labeled in Uptimy |

## Monitors in YAML

The file has four lists, `healthchecks`, `heartbeats`, `channels` and `maintenance`, and the `status_page`, all optional; see [`examples/monitors.yaml`](../examples/monitors.yaml) for every check type, both kinds of schedule, every channel type, a maintenance window and a status page. Monitors from YAML are matched by name: changing one keeps its history, and removing one deletes it on the next start. They're shown read-only in the UI, though you can still pause them during maintenance and, unless the file sets the status page, add them to it. Monitors created in the UI are never touched by the file. Unknown settings are an error, so a typo doesn't go unnoticed.

A file with mistakes doesn't stop the agent. If it doesn't parse (a YAML syntax error, an unknown setting), or two monitors, two channels or two maintenance windows share a name, none of it is applied and everything stays as the last good file left it. If only some entries are invalid, the rest are applied; an invalid one keeps its last good settings, or isn't created if it's new. An invalid status page keeps the last good one. Either way the error is logged and shown on the dashboard and the monitor lists until a restart with a fixed file. A database target whose `${VAR}` is unset or isn't a valid URL is applied too; only its checks fail, saying which variable is wrong.

### Alert channels

`channels` sets up alert channels the same way:

```yaml
channels:
  - name: Ops on Slack
    type: slack                    # slack, discord, teams, telegram, ntfy, pagerduty, email, shoutrrr or webhook
    url: ${SLACK_WEBHOOK_URL}
    repeat_every: 30m              # remind while down and unacknowledged (off by default)
    alert_on_degraded: true        # also when a monitor is slow (off by default)
  - name: On-call
    type: pagerduty
    routing_key: ${PAGERDUTY_ROUTING_KEY}
    monitors: [API, Postgres]      # without it, every monitor
```

A channel's settings are the ones its form in the UI has, with the names in the example file (`url`, `bot_token`, `chat_id`, `topic`, `token`, `routing_key`, `smtp_host`, `smtp_port`, `smtp_security`, `smtp_username`, `smtp_password`, `smtp_from`, `smtp_to`). A setting another channel type uses is an error. `enabled: false` keeps a channel without sending to it.

Text settings can read `${VAR}` from the agent's environment. They're filled in each time an alert is sent and stored as written, so webhook URLs, tokens and passwords stay in a Secret, out of the file, the database and its snapshots. A variable that isn't set doesn't stop the channel from being applied; its alerts fail, saying which variable is missing. The agent's own settings (`ADMIN_PASSWORD`, `UPTIMY_*`, `S3_*`, ...) can't be referenced. When a send fails, the error leaves out the receiver's answer, which could repeat a secret, and keeps its status.

`monitors` names the monitors that alert there, matched by name when an alert goes out. It covers monitors from the file, the UI and Kubernetes discovery, including ones added later. A monitor's form shows these channels ticked, but can't change them.

Channels from the file are matched by name and shown read-only in the UI: you can send a test, not edit or delete them. Channels made in the UI are never touched by the file, even one with the same name.

### Maintenance

`maintenance` schedules planned work, like **Maintenance** in the UI:

```yaml
maintenance:
  - title: Database upgrade
    description: Upgrading to Postgres 17.
    starts: 2026-12-20T02:00:00Z   # RFC 3339, with a zone
    ends: 2026-12-20T03:00:00Z
    monitors: [API, Postgres]      # without it, every monitor
    public: false                  # not announced on the status page (it is by default)
```

`monitors` is matched by name, so it covers monitors from the file, the UI and Kubernetes discovery, including ones created during the window. A window can last up to 31 days. Windows are matched by title: changing one updates it, and removing it from the file deletes it, also while it's running, which sends the alerts it held for monitors still down. A past window is kept while it's in the file (the status page lists completed ones for a week, as usual), so remove old ones when you like. Windows from the file are read-only in the UI: they can't be edited, ended early or deleted there. Windows made in the UI are never touched by the file, even one with the same title.

### Status page

`status_page` sets the status page and the monitors on it:

```yaml
status_page:
  title: Acme status
  description: Questions? ops@acme.example
  website_url: https://acme.example
  accent_color: "#336699"
  domain: status.acme.example      # optional; see Status page
  sections:
    - name: Website
      monitors: [Website]
    - name: API
      monitors:
        - {name: API health, label: API}   # label: the name the page shows
        - Postgres
```

The other settings are `enabled` and `show_events` (both `true` unless set to `false`) and `history_days` (30, 60 or 90; 90 by default). Each section lists its monitors by name, in order, and a monitor can be on the page once. A name no monitor has yet shows as soon as one is created with it. Monitors not listed aren't on the page.

With `status_page` in the file, the editor shows the page read-only: its settings, sections and domain are changed in the file. Logos and the announcement are still set in the UI. Remove `status_page` and the editor takes over on the next start, with the page as the file left it.

Check a file before it ships, in CI or a pre-commit hook, without starting the agent:

```sh
uptimy-agent validate monitors.yaml           # or - for stdin; with no file, MONITORS_FILE / MONITORS_YAML
docker run --rm -v "$PWD:/w" ghcr.io/uptimy/agent validate /w/monitors.yaml
```

It reports every problem with its monitor, channel, maintenance window or status page and exits 1 if there are any. A `${VAR}` a database target or a channel uses that isn't set is a warning, since CI rarely has the secrets; `--strict-env` makes it an error. A database target whose variables don't make a valid URL is also a warning, while a channel whose variables are set to an invalid value is an error. A monitor name in a channel, a maintenance window or the status page that no monitor in the file has is always a warning, since it may be one from the UI or Kubernetes. `--format json` prints a report for tools.

## Users and roles

The agent starts with one admin account (see `ADMIN_USERNAME` / `ADMIN_PASSWORD`). Admins can add people under **Users**:

- **Admin:** can change everything, including users
- **Viewer:** can see monitors, history and settings, but not change them. Credentials such as webhook URLs, auth headers, database passwords and heartbeat ping URLs are hidden from viewers

New users get a temporary password to pass on and choose their own at first sign-in. Admins can reset a password or change a role at any time; the agent won't let you delete or demote yourself or remove the last admin.

**Two-factor sign-in:** anyone can turn it on under **Account → Two-factor sign-in**: scan the QR code with an authenticator app (1Password, Google Authenticator, Authy, ...), confirm a code, and save the 10 recovery codes, each good for one sign-in without the phone. Turning it on signs out your other devices. API tokens aren't affected. An admin can turn it off for another user under **Users**; if nobody who can is able to sign in, run the agent's binary against its data:

```bash
kubectl -n monitoring exec deploy/uptimy-agent -- uptimy-agent reset-2fa admin
docker exec uptimy-agent uptimy-agent reset-2fa admin
```
