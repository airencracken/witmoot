# Automatic backups

Since 0.17.0, the running service makes a verified, compressed backup every 24
hours. You do not need a cron job or timer. The first attempt starts one minute
after startup. Later attempts count from the last successful backup, even
across restarts. A failed attempt retries after 15 minutes, except as
described under [warnings](#warnings).

Backups go to `backups/` inside the data directory. Each snapshot directory
holds `manifest.json` and `snapshot.tar.zst` when `zstd` is on the service's
PATH, or `snapshot.tar.gz` otherwise. Gzip is built in. If zstd is installed
but fails, the backup fails; Witmoot does not fall back to gzip.

## Limits and scheduling

Set these in `/etc/conf.d/witmoot` for OpenRC or `/etc/witmoot/witmoot.env`
for systemd, then restart the service:

```sh
WITMOOT_BACKUP_INTERVAL="24h"
WITMOOT_BACKUP_KEEP="7"
WITMOOT_BACKUP_MAX_BYTES="10737418240"
WITMOOT_BACKUP_COPY_MAX_BYTES="5368709120"
```

- Interval: 1 hour to 365 days. `0` turns automatic backups off.
- Copies kept: 1 to 30, default 7.
- Total compressed archives: default 10 GiB.
- One uncompressed snapshot: default 5 GiB. Raise this cap if your data
  directory is larger.

Rotation removes the oldest copies past either limit and always keeps the
newest one. A snapshot too large for the archive cap is rejected, and existing
backups stay. A failed backup leaves older copies alone. Rotation never
touches manual backups or the ones made before an upgrade.

During a backup, leave free disk space for one uncompressed snapshot plus its
compressed archive.

Owners see the schedule, caps, folder, last success, last error and next
attempt in the **Server** section at the bottom of **Settings**. With backups
turned off it says "Automatic backups are off." Errors also go to the service
log. Backups are never served over the web. They do not include service
configuration or outside credentials; keep those separately.

## Before an upgrade

When a new version of Witmoot has to change the database, it first makes a
verified backup of the database as it was, with `imvault.key` when there is one.
This happens even when automatic backups are off. Nothing is changed until that
backup is complete. New boards, and versions that do not change the database,
make none.

The backup is in the `backups` directory, under a name such as
`witmoot-before-0.37.0-from-0.36.0-20270110T090000.000000000Z-123`. The first one
says `from-schema-36` instead, because older versions did not write down which
one ran. Witmoot keeps the newest two. When an upgrade fails and is tried again,
it also keeps the first backup from before that upgrade began. Daily backups never
push these out, and the size limits above do not apply to them.

Large databases take a while. Witmoot does not answer until the backup and the
upgrade are done, and its log says what it is doing.

If the backup cannot be made, Witmoot leaves the database alone, stops and says
why. Most often the disk is full: the backup needs room for an uncompressed copy
of the database, then for its archive as well. Free some space and start Witmoot
again. To upgrade without a backup, stop the service and run this once:

```sh
sudo witmoot migrate --without-backup
```

With Docker Compose:

```sh
docker compose stop witmoot
docker compose run --rm witmoot migrate --without-backup
docker compose up -d
```

It applies to that one run. The next upgrade makes a backup again.

This backup is on the same disk as the database. It helps when an upgrade goes
wrong, but not when the disk fails, so keep a copy on another machine too.

Versions up to 0.35.0 left plain copies in `witmoot-before-vN-*` directories
beside the database. Witmoot no longer makes or removes those. Delete them when
you no longer need them.

### Go back to the version before

1. Stop the service and install the older version, without starting it.
2. Move `witmoot.db`, `witmoot.db-wal` and `witmoot.db-shm` out of the data
   directory. The last two may not be there. Keep them until you have checked the
   result.
3. Unpack the backup into the data directory, as the service account. For a
   `.zst` archive this needs `zstd`:

   ```sh
   sudo -u witmoot tar -xf /var/lib/witmoot/backups/witmoot-before-VERSION/snapshot.tar.zst -C /var/lib/witmoot
   ```

4. Start the older version.

Anything posted since the upgrade is not in it.

## Warnings

If backups stop, owners see a warning on the front page, with the reason
and the setting to change on **Settings**. A single failure
that passes on the next try does not cause one. A full disk or a size limit
does so at once, and is tried again at the next scheduled backup or a minute
after a restart. Setting the interval to `0` turns off backups and the warning.

## Recovery

Copy completed snapshot directories to another machine and keep them private.
They contain password hashes and private conversations. A local copy will not
survive a lost disk.

The snapshot holds a consistent copy of the SQLite database and `imvault.key`
when present, so members' Imvault connections survive a restore. A missing or
wrong `imvault.key` makes the backup fail.

To test an automatic backup, use the Comfylib rehearsal command. For an
unpacked database backup, use the native command and keep its `imvault.key`
beside the snapshot if members have Imvault connections.

```sh
comfy-rehearse-restore --app witmoot --backup /private/backups/SNAPSHOT
witmoot rehearse-restore --input /private/witmoot-backup/witmoot.db
```

The rehearsal applies migrations to a private temporary copy, verifies the
database and checks that saved Imvault connections can be decrypted. It leaves
your service and original backup alone.

To recover for real, stop the service first. Keep the service account's
ownership and private permissions when you replace its data directory. Images
live in Imvault; back that up separately.
