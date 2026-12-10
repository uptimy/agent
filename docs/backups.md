# Backups

Everything the agent knows lives in one SQLite database in `DATA_DIR`: monitors, their history, alert channels, users and the status page. Snapshots copy it while the agent runs.

## Snapshots

Set `SNAPSHOT_EVERY` (Helm: `snapshots.enabled: true`, every `6h` by default) and the agent writes a consistent copy of the database to `DATA_DIR/snapshots`, named by when it was taken (`uptimy-agent-20261210T150405.123Z.db`), and keeps the newest `SNAPSHOT_KEEP` (4). The first one is taken at startup if there's none yet, and after a restart the schedule carries on from the newest one. A snapshot is a complete database: an agent started with a copy of it as `uptimy-agent.db` picks up where it left off, as long as it isn't an older version than the one that took it.

While a snapshot is written, other work on the database waits for it. That's well under a second for most agents, and a few seconds for a database of hundreds of megabytes.

**Settings → Backups** lists the snapshots kept, says when the last attempt failed and why, and has **Take a snapshot now** (admins), for example before an upgrade. A failed attempt is retried after an hour, or sooner if `SNAPSHOT_EVERY` is shorter. In Prometheus, alert when `uptimy_agent_snapshot_last_success_timestamp_seconds` is older than twice `SNAPSHOT_EVERY`.

Snapshots sit on the same volume as the database, so on their own they protect against a bad upgrade or a mistaken delete, not against losing the volume. For that, upload them.

## Upload to S3

Set an S3-compatible bucket and each snapshot is uploaded to it right after it's taken: AWS S3, Cloudflare R2, Backblaze B2, DigitalOcean Spaces, MinIO and anything else that speaks the S3 API. Setting a bucket turns snapshots on (every `6h` unless `SNAPSHOT_EVERY` says otherwise).

| Variable | Description |
| --- | --- |
| `S3_ENDPOINT` | The service's endpoint, `https://` unless the store is on a network you trust (snapshots hold secrets, and `http://` sends them in the clear): `https://s3.eu-central-1.amazonaws.com`, `https://<account>.r2.cloudflarestorage.com`, `https://s3.eu-central-003.backblazeb2.com`, `https://fra1.digitaloceanspaces.com` |
| `S3_REGION` | The bucket's region; `us-east-1` if unset. R2 takes `auto` |
| `S3_BUCKET` | The bucket, which must exist |
| `S3_PREFIX` | A folder in the bucket, like `agents/prod`; optional |
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | Keys that can put objects in the bucket. Nothing else is needed: the agent never lists, reads or deletes there |

With Helm, set `snapshots.s3.endpoint`, `bucket` (and `region`, `prefix`), and put the keys in a Secret named by `snapshots.s3.existingSecret`:

```sh
kubectl -n monitoring create secret generic uptimy-agent-s3 \
  --from-literal=S3_ACCESS_KEY_ID=... --from-literal=S3_SECRET_ACCESS_KEY=...
```

Objects are named like the local files, under the prefix (`agents/prod/uptimy-agent-20261210T150405.123Z.db`), and requests use path-style addresses (`endpoint/bucket/key`), which all of these services accept. The agent never deletes from the bucket: set a lifecycle rule on the bucket to expire old snapshots (30 days is plenty). Keys that can only put objects still can overwrite one, so to protect snapshots from a stolen key, turn on versioning or object lock (immutable retention) for the bucket.

**Settings → Backups** shows the bucket, and whether each snapshot kept is uploaded. A failed upload keeps the snapshot and is retried an hour later, without taking a new one while that snapshot is still recent. When `SNAPSHOT_EVERY` is an hour or less, the next attempt takes and uploads a new snapshot instead, and the one that failed stays local only. In Prometheus, alert when `uptimy_agent_snapshot_last_upload_timestamp_seconds` is older than twice `SNAPSHOT_EVERY`.

## Keep them private

Snapshots hold everything the database does, including alert channel secrets (webhook URLs, API keys, SMTP passwords), password hashes and two-factor seeds. Keep their copies as private as the agent's data: a private bucket with encryption at rest (the default on AWS, R2 and B2), and keys used for nothing else.
