package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/jackc/pgx/v5"
)

// Manifest says what is in a backup, so that it can be compared with what comes out of it.
type Manifest struct {
	Format    int              `json:"format"`
	Kind      string           `json:"kind"`
	MadeAt    time.Time        `json:"made_at"`
	Database  string           `json:"database"`
	Server    string           `json:"server"` // the version of PostgreSQL
	Migration int64            `json:"migration"`
	Owner     string           `json:"owner"`           // of the tables
	Rows      map[string]int64 `json:"rows"`            // of every table, as the dump saw them
	Skipped   []string         `json:"skipped"`         // tables that were too large to count
	Dump      Part             `json:"database_dump"`   // plain text
	Files     *Part            `json:"files,omitempty"` // plain text
	Vanished  int              `json:"vanished_files"`  // disposed of while they were copied
	Lost      []string         `json:"lost_files"`      // that the server did not have when the backup was made
}

// Part is one object of a backup before it was encrypted.
type Part struct {
	Size    int64   `json:"size"`
	SHA256  string  `json:"sha256"`
	Count   int     `json:"files,omitempty"`
	Seconds float64 `json:"seconds"`
}

// manyRows is above which a table is not counted: that would take longer than the dump.
const manyRows = 5_000_000

// Backup makes backups.
type Backup struct {
	Config Config
	Store  *Store
	Say    func(format string, args ...any)
	now    func() time.Time
}

// New returns something that makes backups.
func New(c Config, s *Store, say func(format string, args ...any)) *Backup {
	return &Backup{Config: c, Store: s, Say: say, now: time.Now}
}

// Run makes a backup. The first daily one of a month is followed by one that is kept for a year.
func (b *Backup) Run(ctx context.Context, kind string) error {
	if kind == Monthly {
		return errors.New("monthly backups come with the daily ones")
	}
	if err := b.make(ctx, kind); err != nil || kind != Daily {
		return err
	}
	monthly, err := b.Store.List(ctx, Monthly)
	if err != nil {
		return err
	}
	if month := "2006-01"; len(monthly) == 0 || monthly[0].At.Format(month) != b.now().UTC().Format(month) {
		if err := b.make(ctx, Monthly); err != nil {
			return err
		}
	}
	if b.Config.Prune {
		return b.Prune(ctx)
	}
	return nil
}

func (b *Backup) make(ctx context.Context, kind string) error {
	if err := b.Config.complete(kind); err != nil {
		return err
	}
	begun := b.now().UTC()
	name := Stored{Kind: kind, At: begun}.Name()
	m := Manifest{Format: 1, Kind: kind, MadeAt: begun}
	if err := b.dump(ctx, name, &m); err != nil {
		return fmt.Errorf("back the database up: %w", err)
	}
	if kind != Hourly { // after the database, so that every file it names has been written
		if err := b.files(ctx, name, &m); err != nil {
			return fmt.Errorf("back the files up: %w", err)
		}
	}
	if m.Files != nil { // the server itself may have lost some
		if err := b.lost(ctx, &m); err != nil {
			return err
		}
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := b.seal(ctx, name+"/"+manifestObject, func(w io.Writer) error { _, err := w.Write(body); return err }); err != nil {
		return err
	}
	b.Say("%s: migration %d, %d tables, database %s in %.1f s", name, m.Migration, len(m.Rows)+len(m.Skipped), bytesOf(m.Dump.Size), m.Dump.Seconds)
	if m.Files != nil {
		b.Say("%s: %d files, %s in %.1f s, %d disposed of meanwhile", name, m.Files.Count, bytesOf(m.Files.Size), m.Files.Seconds, m.Vanished)
	}
	if len(m.Lost) > 0 { // the backup is there, and somebody has to know
		return fmt.Errorf("%s is complete, but %d files that the database names are missing or changed on this server, such as %s", name, len(m.Lost), m.Lost[0])
	}
	return nil
}

// lost notes the files that the database names and this server does not have.
func (b *Backup) lost(ctx context.Context, m *Manifest) error {
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	for _, look := range []func() (map[string]error, int, error){
		func() (map[string]error, int, error) { return documentsMissing(ctx, conn, b.Config.Documents) },
		func() (map[string]error, int, error) { return boardPacksMissing(ctx, conn, b.Config.BoardPacks) },
	} {
		bad, _, err := look()
		if err != nil {
			return err
		}
		m.Lost = append(m.Lost, slices.Sorted(maps.Keys(bad))...)
	}
	return nil
}

// seal stores what write writes, encrypted. Nothing of it touches the disk.
func (b *Backup) seal(ctx context.Context, key string, write func(io.Writer) error) (Part, error) {
	begun := time.Now()
	read, into := io.Pipe()
	plain := &measured{hash: sha256.New()}
	go func() {
		encrypted, err := age.Encrypt(into, b.Config.Recipients...)
		if err == nil {
			err = write(io.MultiWriter(encrypted, plain))
		}
		if err == nil {
			err = encrypted.Close()
		}
		_ = into.CloseWithError(err) // nil is the end of it
	}()
	_, err := b.Store.put(ctx, key, read)
	_ = read.CloseWithError(errors.Join(err, io.ErrClosedPipe)) // whoever still writes stops
	return Part{Size: plain.size, SHA256: hex.EncodeToString(plain.hash.Sum(nil)), Seconds: time.Since(begun).Seconds()}, err
}

type measured struct {
	hash interface {
		io.Writer
		Sum([]byte) []byte
	}
	size int64
}

func (m *measured) Write(p []byte) (int, error) {
	m.size += int64(len(p))
	return m.hash.Write(p)
}

// dump stores the database as it is at one moment, and what a restored one has to have.
func (b *Backup) dump(ctx context.Context, name string, m *Manifest) error {
	conn, err := pgx.Connect(ctx, "") // PGHOST and the others
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	return pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var snapshot string
		if err := tx.QueryRow(ctx, `SELECT pg_export_snapshot(),CURRENT_DATABASE(),CURRENT_SETTING('server_version')`).Scan(&snapshot, &m.Database, &m.Server); err != nil {
			return err
		}
		var err error
		if m.Migration, m.Owner, err = state(ctx, tx); err != nil {
			return err
		}
		if m.Rows, m.Skipped, err = count(ctx, tx, nil); err != nil {
			return err
		}
		m.Dump, err = b.seal(ctx, name+"/"+databaseObject, func(w io.Writer) error {
			// Which database, as whom and with what password stands in the environment, not in the list of processes.
			command := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--no-password", "--no-privileges", "--snapshot="+snapshot)
			return run(command, w, nil)
		})
		return err
	})
}

// run runs a program of PostgreSQL and returns what it complained about.
func run(command *exec.Cmd, out io.Writer, in io.Reader) error {
	var said bytes.Buffer
	command.Stdout, command.Stdin, command.Stderr = out, in, &said
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(command.Path), err, strings.TrimSpace(said.String()[:min(said.Len(), 2000)]))
	}
	return nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// state returns the last migration and who owns the tables. A migration that failed half way is not backed up in silence.
func state(ctx context.Context, db querier) (migration int64, owner string, err error) {
	var dirty bool
	if err := db.QueryRow(ctx, `SELECT version,dirty FROM schema_migrations`).Scan(&migration, &dirty); err != nil {
		return 0, "", fmt.Errorf("read the last migration: %w", err)
	}
	if dirty {
		return migration, "", fmt.Errorf("migration %d has stopped half way", migration)
	}
	err = db.QueryRow(ctx, `SELECT tableowner FROM pg_tables WHERE schemaname='public' AND tablename='schema_migrations'`).Scan(&owner)
	return migration, owner, err
}

// count counts the rows of every table. Those in known are counted, whatever their size; nil leaves the largest out.
func count(ctx context.Context, db querier, known map[string]int64) (rows map[string]int64, skipped []string, err error) {
	found, err := db.Query(ctx, `SELECT n.nspname,c.relname,c.reltuples::bigint FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relkind='r' AND n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg\_%' ORDER BY 1,2`)
	if err != nil {
		return nil, nil, err
	}
	type table struct {
		Schema, Name string
		About        int64
	}
	tables, err := pgx.CollectRows(found, pgx.RowToStructByPos[table])
	if err != nil {
		return nil, nil, err
	}
	rows = map[string]int64{}
	for _, t := range tables {
		name := t.Schema + "." + t.Name
		if _, wanted := known[name]; !wanted && t.About > manyRows {
			skipped = append(skipped, name)
			continue
		}
		var n int64
		if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM "+pgx.Identifier{t.Schema, t.Name}.Sanitize()).Scan(&n); err != nil {
			return nil, nil, err
		}
		rows[name] = n
	}
	return rows, skipped, nil
}

// The directories in the archive of the files.
const (
	documents  = "documents"
	boardPacks = "board-packs"
)

func (b *Backup) files(ctx context.Context, name string, m *Manifest) error {
	n := 0
	part, err := b.seal(ctx, name+"/"+filesObject, func(w io.Writer) error {
		archive := tar.NewWriter(w)
		for at, dir := range map[string]string{documents: b.Config.Documents, boardPacks: b.Config.BoardPacks} {
			err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
				switch {
				case errors.Is(err, fs.ErrNotExist) && file != dir:
					m.Vanished++
					return nil
				case err != nil:
					return err
				case ctx.Err() != nil:
					return ctx.Err()
				case !entry.Type().IsRegular():
					return nil
				}
				relative, err := filepath.Rel(dir, file)
				if err != nil {
					return err
				}
				err = add(archive, file, path.Join(at, filepath.ToSlash(relative)))
				if errors.Is(err, fs.ErrNotExist) {
					m.Vanished++
					return nil
				}
				n++
				return err
			})
			if err != nil {
				return err
			}
		}
		return archive.Close()
	})
	part.Count, m.Files = n, &part
	return err
}

func add(archive *tar.Writer, file, name string) error {
	opened, err := os.Open(file) // #nosec G304 -- below the directories that the operator names
	if err != nil {
		return err
	}
	defer func() { _ = opened.Close() }()
	about, err := opened.Stat()
	if err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: name, Size: about.Size(), Mode: 0o640, ModTime: about.ModTime(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err = io.CopyN(archive, opened, about.Size()) // files are written once and never changed
	return err
}

func bytesOf(n int64) string {
	size, units := float64(n), []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for ; size >= 1024 && i < len(units)-1; i++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %s", size, units[i])
}
