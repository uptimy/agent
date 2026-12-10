# Backups

Everything the agent knows lives in one SQLite database in `DATA_DIR`: monitors, their history, alert channels, users and the status page. Snapshots copy it while the agent runs.

## Snapshots

Set `SNAPSHOT_EVERY` (Helm: `snapshots.enabled: true`, every `6h` by default) and the agent writes a consistent copy of the database to `DATA_DIR/snapshots`, named by when it was taken (`uptimy-agent-20261210T150405.123Z.db`), and keeps the newest `SNAPSHOT_KEEP` (4). The first one is taken at startup if there's none yet, and after a restart the schedule carries on from the newest one. A snapshot is a complete database: an agent started with a copy of it as `uptimy-agent.db` picks up where it left off, as long as it isn't an older version than the one that took it.

While a snapshot is written, other work on the database waits for it. That's well under a second for most agents, and a few seconds for a database of hundreds of megabytes.

**Settings → Backups** lists the snapshots kept, says when the last attempt failed and why, and has **Take a snapshot now** (admins), for example before an upgrade. A failed attempt is retried after an hour, or sooner if `SNAPSHOT_EVERY` is shorter. In Prometheus, alert when `uptimy_agent_snapshot_last_success_timestamp_seconds` is older than twice `SNAPSHOT_EVERY`.

Snapshots sit on the same volume as the database, so they protect against a bad upgrade or a mistaken delete, not against losing the volume. Copy them somewhere else if that matters (`kubectl cp`, a volume snapshot, a backup job).

Snapshots hold everything the database does, including alert channel secrets (webhook URLs, API keys, SMTP passwords), password hashes and two-factor seeds. Keep their copies as private as the agent's data.
