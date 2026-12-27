# Backup and restore

For an installation as [DEPLOYMENT.md](../DEPLOYMENT.md) describes it: one server with PostgreSQL and
systemd. Code: `cmd/odyssey-backup`, `internal/backup`; units: `deploy/dr/`.

| Backup | Holds | When | Kept |
| --- | --- | --- | --- |
| `hourly` | the database | every hour at :07 | 7 days |
| `daily` | the database, documents, board packs | at 01:30 | 90 days |
| `monthly` | the same | with the first daily one of a month | 365 days |

At most the work of an hour is lost, and the files of a day. Redis is not backed up: people sign in again, and tasks that
were waiting there are gone (events that the application must not lose are in the database).

- **Encrypted before it leaves the server**, with [age](https://age-encryption.org), for a public key. The private key is
  never on the server: whoever breaks in cannot read old backups. Nothing is written to the disk on the way.
- **A backup is there when its index is**, which is written last, and when every part is as large as the index says. The
  manifest, encrypted like the rest, names the last migration, the owner of the tables, the number of rows of every table
  at that moment, and the checksums. A restore is compared with it.
- **Files are those that the database names** at the moment of the dump, also behind links to another disk. Whatever else lies in
  the directories is left out. What is disposed of while the backup runs is in the manifest, and no loss.
- **It says what the server has lost.** If the file of a document is not there, or is not what was uploaded, the backup is
  made and the unit fails all the same, so that somebody looks. The journal names the
  files. Those that cannot be brought back go, line by line, into the file of `BACKUP_KNOWN_LOST_FILE`; from then on
  only others are reported.
- **Not in it**, so keep it in another place than the server, for instance in a password manager, and look at it whenever
  you practise:
  - `/opt/odyssey/.env`, above all `APP_MASTER_KEY`: without it the credentials of connections and second steps cannot be
    opened, whatever is restored. Also the settings of nginx and systemd.
  - the private key of the backup, and the address, bucket, prefix and a reading key of the storage: without them the
    backups are out of reach on the day the server is gone.
  - the roles of PostgreSQL and their passwords. The tables come back for the role that `restore` names.
  - board packs that the application keeps in object storage (`BOARD_PACK_STORAGE_DRIVER=s3`). That bucket needs versions, and
    a copy of its own. Documents are always on the disk.

## Set it up

1. **Keys**, on another machine than the server: `age-keygen -o odyssey-backup.key`. Keep that file in two safe places,
   and not together with the backups. The line `public key: age1…` goes into the configuration.
2. **Storage** in another place than the server, with a bucket that is not public, and **with versions or object lock
   switched on**: whoever may put objects may also replace them, so that without either an intruder can destroy the
   backups with the key of the server. That key may put objects, abort uploads, list, and get `*/index.json`; it does not
   need to read the rest, and must not delete. Have the storage remove old backups and old versions:
   `deploy/dr/lifecycle.json`, with your prefix. These rules go by date alone: when nothing new comes, they remove the
   last backup as well in the end, which is one more reason for the check on another machine (below).
3. **The program**, built from the revision that runs:
   `CGO_ENABLED=0 go build -trimpath -o odyssey-backup ./cmd/odyssey-backup`. Install it as
   `/usr/local/bin/odyssey-backup`, outside of the releases, so that it is there when one is broken. It needs `pg_dump`
   of the same major version as the server. What a newer one writes may not go back into the older server (17 into 15
   does not), so it is refused unless `BACKUP_PG_DUMP_NEWER=yes` says that a restore has worked.
4. **A user** that can read and nothing else:

   ```bash
   sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin odyssey-backup
   sudo -u postgres psql -c "CREATE ROLE odyssey_backup LOGIN" -c "GRANT pg_read_all_data TO odyssey_backup"
   ```

   With `peer` in `pg_hba.conf` and the map `backup odyssey-backup odyssey_backup` in `pg_ident.conf` there is no
   password. The daily unit may read the files of the application (`CAP_DAC_READ_SEARCH`), and write none.
5. **Configuration**: copy `deploy/dr/backup.env.example` to `/etc/odyssey-backup/backup.env`, owner
   `root:odyssey-backup`, mode `0640`. Passwords stand there or in a file for `PGPASSFILE` (owner `odyssey-backup`, mode
   `0600`: PostgreSQL ignores any other), never in a command.
6. **Timers**:

   ```bash
   sudo install -m 0644 deploy/dr/*.service deploy/dr/*.timer /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl start odyssey-backup-daily.service odyssey-backup-hourly.service
   sudo systemctl enable --now odyssey-backup-hourly.timer odyssey-backup-daily.timer odyssey-backup-check.timer
   ```

7. **See that somebody is told**: `sudo systemctl start odyssey-backup-failed@test.service` sends an email.
8. **Restore once** before you rely on it, see below.

`odyssey-backup-check` fails when the newest whole backup is older than 2 hours (hourly), 32 hours (daily) or 32 days
(monthly), when a newer one has lost a part, and when one has a date to come. It cannot tell you that the whole server is
gone: run `odyssey-backup check` on another machine as well, with a key that can only read.

**Before a release with migrations**, stop the timers (`sudo systemctl stop 'odyssey-backup-*.timer'`), wait for a backup that
is running, and start them again afterwards. A dump holds its tables, so that a migration waits for it or gives up.

## Restore

On the machine that will run the application. You need the program, `pg_restore` of the version of `pg_dump` or a newer one,
the private key for as long as it takes, and what the list above says to keep in another place.

1. **PostgreSQL**, of the same major version as before or a newer one, with the role that will own the tables. It is the role
   in `PG_DSN`; `restore` names the one of the backup and stops before it changes anything if there is none, and `--owner`
   names another. On a new machine:

   ```bash
   sudo -u postgres createuser --login --pwprompt odyssey_user
   ```

2. **Settings**: copy `deploy/dr/restore.env.example` to `restore.env` (mode `0600`), and fill it in: the storage with a key
   that may read, and how to reach PostgreSQL as the owner of the tables. Load them into the shell you work in, and look:

   ```bash
   set -a; . ./restore.env; set +a
   ```

   ```bash
   odyssey-backup list
   ```

3. **Choose one.** There is no "latest", so that nobody brings back a database that was already broken. Make a new database,
   and leave the old one alone until the new one works:

   ```bash
   sudo -u postgres createdb --owner odyssey_user odyssey_new
   ```

4. **The environment file** of the application, from where you keep it, at `/opt/odyssey/.env`. Leave `--env-file` out below if you
   do not have it; then nobody checks that the master key fits.

5. **Restore**, as a user who may write the two new directories; `PGDATABASE` in `restore.env` and `--database` name the
   same database, so that nobody hits another by accident:

   ```bash
   odyssey-backup restore --from daily/2026-12-27T01-32-10Z \
     --identity odyssey-backup.key --database odyssey_new \
     --documents /var/lib/odyssey/storage-new --board-packs /var/lib/odyssey/boardpacks-new \
     --env-file /opt/odyssey/.env
   ```

It refuses a database that is not the named one, that others are connected to, or that has tables, unless you say
`--overwrite` (then it reads the dump to its end before it removes them); and directories that have files, always. A restore that fails in the middle leaves an empty
database. Then it
compares, and ends with an error that names all that does not fit: the migration, the rows of every table, the owner, each
document with its checksum, each board pack with its size, and whether `APP_MASTER_KEY` of the environment file opens the secrets.

After that:

1. Give the directories to the user of the application (`chown -R odyssey:odyssey`), and point `PG_DSN`,
   `DOCUMENT_STORAGE_DIR` and `BOARD_PACK_STORAGE` to the new places, or rename them. Board packs are found by their name in
   the present directory, wherever they were when they were made.
2. The release has to fit the migration that was named. A newer release migrates the database when it is deployed; an older
   one does not work with it.
3. For newer data than the last daily backup: restore the database from an `hourly` one, without the two directories, and
   the files from the last daily one into another database. Documents of the time in between are named as missing by
   `odyssey-backup verify --documents … --env-file …`.
4. Start the application and the worker. What went out after the backup was made is not known to it: payments, emails, and
   orders at a marketplace. Compare the bank and the providers before anything is paid.
5. Remove the private key from the machine.

If the program is not at hand, the usual tools do. Any client for S3 fetches the objects of one backup, here that of AWS:

```bash
aws s3 cp --recursive --endpoint-url "$BACKUP_S3_ENDPOINT" "s3://$BACKUP_S3_BUCKET/$BACKUP_S3_PREFIX/daily/2026-12-27T01-32-10Z/" .
```

```bash
age -d -i odyssey-backup.key database.dump.age | pg_restore --no-owner --role=odyssey_user -d odyssey_new
```

```bash
age -d -i odyssey-backup.key files.tar.age | tar x
```

## Practise

Four times a year, on another machine than the server, with a daily backup chosen by somebody: write down the date, the
backup, how long each part took (the program says it) and what was missing. **State no recovery time that nobody has
measured.** So far there is one measurement, on a development machine on 26 December 2026, with storage on the same
machine: 431 tables of demonstration data and 286 MB of files were back and compared in 19 seconds. A real
installation has more, and has to fetch it first.
