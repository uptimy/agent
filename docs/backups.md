# Backups

Everything the agent knows lives in one SQLite database in `DATA_DIR`: monitors, their history, alert channels, users and the status page. Snapshots copy it while the agent runs, and `uptimy-agent restore` puts one back.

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
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | Keys that can put objects in the bucket. [Restoring](#restore) from it also needs list and read. The agent never deletes there; [Litestream](#continuous-replication-with-litestream) does, for its own old files |

With Helm, set `snapshots.s3.endpoint`, `bucket` (and `region`, `prefix`), and put the keys in a Secret named by `snapshots.s3.existingSecret`:

```sh
kubectl -n monitoring create secret generic uptimy-agent-s3 \
  --from-literal=S3_ACCESS_KEY_ID=... --from-literal=S3_SECRET_ACCESS_KEY=...
```

Objects are named like the local files, under the prefix (`agents/prod/uptimy-agent-20261210T150405.123Z.db`), and requests use path-style addresses (`endpoint/bucket/key`), which all of these services accept. The agent never deletes from the bucket: set a lifecycle rule on the bucket to expire old snapshots (30 days is plenty), filtered to the snapshots' names (`agents/prod/uptimy-agent-`) so it leaves [Litestream](#continuous-replication-with-litestream)'s files alone. Keys that can only put objects still can overwrite one, so to protect snapshots from a stolen key, turn on versioning or object lock (immutable retention) for the bucket.

**Settings → Backups** shows the bucket, and whether each snapshot kept is uploaded. A failed upload keeps the snapshot and is retried an hour later, without taking a new one while that snapshot is still recent. When `SNAPSHOT_EVERY` is an hour or less, the next attempt takes and uploads a new snapshot instead, and the one that failed stays local only. In Prometheus, alert when `uptimy_agent_snapshot_last_upload_timestamp_seconds` is older than twice `SNAPSHOT_EVERY`.

## Restore

`uptimy-agent restore` puts a snapshot in place of the database. Stop the agent first, then run it with the same `DATA_DIR` (and `S3_*` settings, to restore from the bucket):

```sh
uptimy-agent restore /data/snapshots/uptimy-agent-20261210T150405.123Z.db   # a local snapshot
uptimy-agent restore s3://my-backups/agents/prod/uptimy-agent-20261210T150405.123Z.db
uptimy-agent restore latest   # the newest snapshot in S3_BUCKET under S3_PREFIX
```

The snapshot is checked before anything changes: a damaged file, something that isn't an agent database, or a snapshot from a newer agent version than this one is refused. The database it replaces is kept next to it as `uptimy-agent.db.before-restore-<time>`. Start the agent and it picks up from the snapshot, upgrading it if it came from an older version. A restore signs everyone out. Everything else comes back as it was when the snapshot was taken, so check what changed since: revoke any API token you revoked since and change any password you changed since, turn two-factor sign-in back on for anyone who set it up later, and remove alert channels you removed later.

**Never run a restored copy next to the original while it's connected to Uptimy Cloud.** The connection is part of the database, so both would act as the same agent there: each deletes the other's monitors in Cloud, with their history, once the two differ, and incidents open and resolve as they disagree. Stop the original for good before starting the copy, also when moving to another cluster.

**A connected agent also deletes from Cloud what it doesn't know.** Monitors added since the snapshot are gone from the agent after a restore, so it deletes them in Cloud too, with their history. For a planned move or a rollback you choose, restore the newest snapshot you can, and when moving, take one right before stopping the original and change no monitors in between. A monitor edited since the snapshot can keep its newer settings in Cloud or go back to the snapshot's, so compare the two after a rollback, and edit it in the agent to send its settings again. If the monitors file has monitors the snapshot doesn't, one of them can take over the Cloud monitor, and its history, of another added since. To avoid that, start the restored agent once with the file as it was at the snapshot, and add them once the monitors created since the snapshot are gone from Cloud.

With Docker, run it in a one-off container on the agent's volume while the agent's container is stopped:

```sh
docker stop uptimy-agent
docker run --rm -v uptimy-agent:/data ghcr.io/uptimy/agent restore /data/snapshots/uptimy-agent-20261210T150405.123Z.db
docker start uptimy-agent
```

### On Kubernetes

Set `restore.fromLatest: true` with `snapshots.s3`, and an init container restores the newest snapshot from the bucket whenever the pod starts on a volume with no database: after losing the volume, or when moving the agent to another cluster (stop the old one first). It does nothing when there already is a database, or when the bucket has no snapshot yet, so it's safe to leave on. Its keys need to list and read the bucket.

To roll back to a particular snapshot instead, scale the agent to zero and run the restore in a pod that mounts its volume, or delete the volume's database so the init container restores the newest one.

## Continuous replication with Litestream

Snapshots lose whatever changed since the last one. To lose only seconds, run [Litestream](https://litestream.io) next to the agent: it streams every change to the database to the bucket, and restores it from there.

With Helm, set `litestream.enabled: true` alongside `snapshots.s3`. The chart adds a Litestream sidecar that replicates to the same bucket under `<prefix>/litestream` (`litestream` without a prefix), with the same keys, and an init container that restores the database from that replica whenever the pod starts on a volume without one. Use it instead of `restore.fromLatest`; the chart refuses both. Snapshots carry on as before, as restore points you can pick.

Elsewhere, point Litestream at the agent's database (`DATA_DIR/uptimy-agent.db`):

```yaml
dbs:
  - path: /data/uptimy-agent.db
    replica:
      type: s3
      endpoint: https://s3.eu-central-1.amazonaws.com
      region: eu-central-1
      bucket: my-backups
      path: agents/prod/litestream
      force-path-style: true
```

with the keys in `LITESTREAM_ACCESS_KEY_ID` and `LITESTREAM_SECRET_ACCESS_KEY`.

The agent already uses the SQLite settings Litestream asks for (WAL, a 5 second busy timeout, `synchronous=NORMAL`), and leaves checkpointing to SQLite's default, which Litestream works with. CI runs a drill with Litestream 0.5.18: about 20 MB written through many checkpoints and a snapshot while it replicates, then the replica restored and compared row for row.

With Litestream on, restore from its replica. On an empty volume the chart's init container does it. Otherwise stop the agent and Litestream, restore the replica to a separate file, and install that with `uptimy-agent restore`, which keeps the current database (with its `-wal` and `-shm` files) aside and removes Litestream's local state (`.uptimy-agent.db-litestream`). On a host with both binaries, with `DATA_DIR` exported as the agent has it (`export DATA_DIR=/srv/agent`):

```sh
litestream restore -o "$DATA_DIR/from-replica.db" "$DATA_DIR/uptimy-agent.db" &&
  uptimy-agent restore "$DATA_DIR/from-replica.db" &&
  rm "$DATA_DIR/from-replica.db"
```

then start the agent and Litestream again. If `uptimy-agent restore` fails, delete `from-replica.db` before you retry: Litestream won't write over it.

With Helm, scale the agent to zero and run the same three steps in pods that mount its volume at `/data`: `litestream restore -o /data/from-replica.db /data/uptimy-agent.db` with the Litestream image and the chart's `…-litestream` ConfigMap mounted as `/etc/litestream.yml` and the keys in its environment, as the sidecar has them, then `uptimy-agent restore /data/from-replica.db` with the agent image, then `rm /data/from-replica.db` with the Litestream image (the agent image has no shell). Scale the agent back up.

Turn Litestream on where the agent already runs, not as part of moving it to a new volume or cluster. The init container restores from the replica, and until Litestream has run once there is none, so a moved agent would start with an empty database even though the bucket has snapshots. To move an agent that has only snapshots, move it with `restore.fromLatest`, then switch to Litestream.

To go back to a snapshot instead, stop the agent and Litestream, run `uptimy-agent restore` with the snapshot, and once that succeeds delete Litestream's replica: every object under the replica `path` in Litestream's config (with the chart, in its `…-litestream` ConfigMap, such as `uptimy-agent-litestream`). Then start Litestream again, and it starts a new replica from the restored database. A replica left in place is ahead of the restored database, and Litestream would not replicate over it.

## Keep them private

Snapshots hold everything the database does, including alert channel secrets (webhook URLs, API keys, SMTP passwords), password hashes and two-factor seeds. Keep their copies as private as the agent's data: a private bucket with encryption at rest (the default on AWS, R2 and B2), and keys used for nothing else.
