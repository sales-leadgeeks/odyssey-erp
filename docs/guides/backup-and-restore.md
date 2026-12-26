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
- **A backup is there when its manifest is**, which is written last. It names the last migration, the owner of the tables,
  the number of rows of every table at that moment, and the checksums. A restore is compared with it.
- **It says what the server has lost.** If the database names a document whose file is missing or changed, the daily
  backup is made and the unit fails all the same, so that somebody looks.
- **Not in it:** `/opt/odyssey/.env`, the settings of nginx and systemd, and the backup key. Keep `APP_MASTER_KEY`
  apart, for instance in a password manager: without it the credentials of connections and second steps cannot be
  opened, whatever is restored.

## Set it up

1. **Keys**, on another machine than the server: `age-keygen -o odyssey-backup.key`. Keep that file in two safe places,
   and not together with the backups. The line `public key: age1…` goes into the configuration.
2. **Storage** in another place than the server, with a bucket that is not public. Its key for the server may put, list
   and get objects and abort uploads, not delete. Have the storage remove old backups: `deploy/dr/lifecycle.json`, with
   your prefix. Versioning or object lock keep backups from somebody who has the key.
3. **The program**, built from the revision that runs:
   `CGO_ENABLED=0 go build -trimpath -o odyssey-backup ./cmd/odyssey-backup`. Install it as
   `/usr/local/bin/odyssey-backup`, outside of the releases, so that it is there when one is broken. It needs `pg_dump`
   of the same major version as the server, or a newer one.
4. **A user** that can read and nothing else:

   ```bash
   sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin odyssey-backup
   sudo -u postgres psql -c "CREATE ROLE odyssey_backup LOGIN" -c "GRANT pg_read_all_data TO odyssey_backup"
   ```

   With `peer` in `pg_hba.conf` and the map `backup odyssey-backup odyssey_backup` in `pg_ident.conf` there is no
   password. The daily unit may read the files of the application (`CAP_DAC_READ_SEARCH`), and write none.
5. **Configuration**: copy `deploy/dr/backup.env.example` to `/etc/odyssey-backup/backup.env`, owner
   `root:odyssey-backup`, mode `0640`. Passwords stand there or in a file for `PGPASSFILE`, never in a command.
6. **Timers**:

   ```bash
   sudo install -m 0644 deploy/dr/*.service deploy/dr/*.timer /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl start odyssey-backup-daily.service odyssey-backup-hourly.service
   sudo systemctl enable --now odyssey-backup-hourly.timer odyssey-backup-daily.timer odyssey-backup-check.timer
   ```

7. **See that somebody is told**: `sudo systemctl start odyssey-backup-failed@test.service` sends an email.
8. **Restore once** before you rely on it, see below.

`odyssey-backup-check` fails when the newest backup is older than 2 hours (hourly), 26 hours (daily) or 32 days
(monthly). It cannot tell you that the whole server is gone: run `odyssey-backup check` on another machine as well, with a
key that can only read.

## Restore

On the machine that will run the application, with the private key at hand for as long as it takes.

```bash
odyssey-backup list
```

Choose one: there is no "latest" for the restore, so that nobody brings back a database that was already broken. Make a
new database, and leave the old one alone until the new one works:

```bash
sudo -u postgres createdb --owner odyssey odyssey_new
```

```bash
PGDATABASE=odyssey_new PGUSER=odyssey odyssey-backup restore --from daily/2026-12-27T01-32-10Z \
  --identity odyssey-backup.key --database odyssey_new \
  --documents /var/lib/odyssey/storage-new --board-packs /var/lib/odyssey/boardpacks-new \
  --env-file /opt/odyssey/.env
```

It refuses a database that is not the named one, that others are connected to, or that has tables, unless you say
`--overwrite`; and directories that have files, always. The database comes back in one transaction or not at all. Then it
compares, and ends with an error that names all that does not fit: the migration, the rows of every table, the owner, each
document with its checksum, the board packs, and whether `APP_MASTER_KEY` of the environment file opens the secrets.

After that:

1. Give the directories to the user of the application (`chown -R odyssey:odyssey`), and point `PG_DSN`,
   `DOCUMENT_STORAGE_DIR` and `BOARD_PACK_STORAGE` to the new places, or rename them.
2. The release has to fit the migration that was named. A newer release migrates the database when it is deployed; an older
   one does not work with it.
3. For newer data than the last daily backup: restore the database from an `hourly` one, without the two directories, and
   the files from the last daily one into another database. Documents of the time in between are named as missing by
   `odyssey-backup verify --documents … --env-file …`.
4. Start the application and the worker. What went out after the backup was made is not known to it: payments, emails, and
   orders at a marketplace. Compare the bank and the providers before anything is paid.
5. Remove the private key from the machine.

If the program is not at hand, the usual tools do: `age -d -i odyssey-backup.key database.dump.age | pg_restore
--no-owner --role=odyssey -d odyssey_new`, and `age -d … files.tar.age | tar x`.

## Practise

Four times a year, on another machine than the server, with a daily backup chosen by somebody: write down the date, the
backup, how long each part took (the program says it) and what was missing. **State no recovery time that nobody has
measured.** So far there is one measurement, on a development machine on 26 December 2026, with storage on the same
machine: 431 tables of demonstration data and 286 MB of files were back and compared in 19 seconds. A real
installation has more, and has to fetch it first.
