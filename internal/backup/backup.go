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
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	Tools     int              `json:"tools"`  // the major version of pg_dump: pg_restore must not be older
	Migration int64            `json:"migration"`
	Owner     string           `json:"owner"`           // of the tables
	Rows      map[string]int64 `json:"rows"`            // of every table, as the dump saw them
	Skipped   []string         `json:"skipped"`         // tables that were too large to count
	Dump      Part             `json:"database_dump"`   // plain text
	Files     *Part            `json:"files,omitempty"` // plain text
	Vanished  int              `json:"vanished_files"`  // disposed of while they were copied
	Lost      []string         `json:"lost_files"`      // that the server did not have when the backup was made
	NoFiles   int              `json:"no_files"`        // sockets and the like in the directories
}

// Part is one object of a backup before it was encrypted.
type Part struct {
	Size    int64   `json:"size"`
	SHA256  string  `json:"sha256"`
	Count   int     `json:"files,omitempty"`
	Seconds float64 `json:"seconds"`
	stored  int64   // encrypted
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
	// Files that the server has lost are a reason to tell somebody, and none to leave the rest undone.
	err := b.make(ctx, kind)
	if err != nil && !errors.Is(err, errLost) || kind != Daily {
		return err
	}
	monthly, failed := b.Store.List(ctx, Monthly)
	if failed != nil {
		return errors.Join(err, failed)
	}
	if month := "2006-01"; len(monthly) == 0 || monthly[0].At.Format(month) != b.now().UTC().Format(month) {
		if failed := b.make(ctx, Monthly); failed != nil && !errors.Is(failed, errLost) {
			return errors.Join(err, failed)
		}
	}
	if b.Config.Prune {
		err = errors.Join(err, b.Prune(ctx))
	}
	return err
}

var errLost = errors.New("the database names files that this server does not have")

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
	stored := map[string]int64{databaseObject: m.Dump.stored}
	if kind != Hourly { // after the database, so that every file it names has been written
		archived, err := b.files(ctx, name, &m)
		if err != nil {
			return fmt.Errorf("back the files up: %w", err)
		}
		stored[filesObject] = m.Files.stored
		// What went into the archive counts, and not what lies on the disk.
		if err := b.lost(ctx, archived, &m); err != nil {
			return err
		}
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	manifest, err := b.seal(ctx, name+"/"+manifestObject, func(w io.Writer) error { _, err := w.Write(body); return err })
	if err != nil {
		return err
	}
	stored[manifestObject] = manifest.stored
	index, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if _, err := b.Store.put(ctx, name+"/"+indexObject, bytes.NewReader(index)); err != nil {
		return err
	}
	if _, err := b.Store.find(ctx, kind, begun.Truncate(time.Second)); err != nil { // the storage said yes to all of it
		return fmt.Errorf("the storage does not have what was stored: %w", err)
	}
	b.Say("%s: migration %d, %d tables, database %s in %.1f s", name, m.Migration, len(m.Rows)+len(m.Skipped), bytesOf(m.Dump.Size), m.Dump.Seconds)
	if m.Files != nil {
		b.Say("%s: %d files, %s in %.1f s, %d disposed of meanwhile", name, m.Files.Count, bytesOf(m.Files.Size), m.Files.Seconds, m.Vanished)
	}
	if m.NoFiles > 0 {
		b.Say("%s: %d things in the directories are no files, and were left out", name, m.NoFiles)
	}
	return b.tell(name, m.Lost)
}

// tell names the files that the server has lost, except those that somebody has written down as known.
func (b *Backup) tell(name string, lost []string) error {
	known := map[string]bool{}
	if b.Config.KnownLost != "" {
		text, err := os.ReadFile(b.Config.KnownLost)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(text)) {
			known[strings.TrimSpace(line)] = true
		}
	}
	fresh := slices.DeleteFunc(slices.Clone(lost), func(file string) bool { return known[file] })
	if len(lost) > len(fresh) {
		b.Say("%s: %d files are known to be lost", name, len(lost)-len(fresh))
	}
	if len(fresh) == 0 {
		return nil
	}
	return fmt.Errorf("%s is complete, but %w. Bring them back, or write these lines into the file of BACKUP_KNOWN_LOST_FILE:\n%s", name, errLost, strings.Join(fresh[:min(len(fresh), 200)], "\n"))
}

// lost notes the files that the database names and the archive does not have.
func (b *Backup) lost(ctx context.Context, archived map[string]Part, m *Manifest) error {
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	named, err := namedFiles(ctx, conn)
	if err != nil {
		return err
	}
	for _, file := range named {
		if got, there := archived[file.at]; !there || !file.is(got) {
			m.Lost = append(m.Lost, file.String())
		}
	}
	slices.Sort(m.Lost)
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
	stored, err := b.Store.put(ctx, key, read)
	_ = read.CloseWithError(errors.Join(err, io.ErrClosedPipe)) // whoever still writes stops
	return Part{Size: plain.size, SHA256: hex.EncodeToString(plain.hash.Sum(nil)), Seconds: time.Since(begun).Seconds(), stored: stored}, err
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
		// The dump may take longer than an idle transaction is allowed to live.
		if _, err := tx.Exec(ctx, `SET LOCAL idle_in_transaction_session_timeout=0`); err != nil {
			return err
		}
		var snapshot string
		var major int
		if err := tx.QueryRow(ctx, `SELECT pg_export_snapshot(),CURRENT_DATABASE(),CURRENT_SETTING('server_version'),CURRENT_SETTING('server_version_num')::int/10000`).Scan(&snapshot, &m.Database, &m.Server, &major); err != nil {
			return err
		}
		var err error
		if m.Tools, err = toolVersion(ctx, "pg_dump"); err != nil {
			return err
		}
		if m.Tools > major && !b.Config.NewerTools {
			return fmt.Errorf("pg_dump is of version %d and the server of %d: what it writes may not go back into a server like this one (17 into 15 does not). Install the tools of version %d, or say BACKUP_PG_DUMP_NEWER=yes after a restore has worked with these", m.Tools, major, major)
		}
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

var versionOf = regexp.MustCompile(`\) (\d+)`)

// toolVersion returns the major version of a program of PostgreSQL.
func toolVersion(ctx context.Context, program string) (int, error) {
	said, err := exec.CommandContext(ctx, program, "--version").Output() // #nosec G204 -- pg_dump or pg_restore
	if err != nil {
		return 0, fmt.Errorf("%s: %w", program, err)
	}
	found := versionOf.FindSubmatch(said)
	if found == nil {
		return 0, fmt.Errorf("%s does not say its version: %q", program, said)
	}
	return strconv.Atoi(string(found[1]))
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

// files archives all that is in the directories, and returns what went into the archive.
func (b *Backup) files(ctx context.Context, name string, m *Manifest) (archived map[string]Part, err error) {
	archived = map[string]Part{}
	part, err := b.seal(ctx, name+"/"+filesObject, func(w io.Writer) error {
		archive := tar.NewWriter(w)
		for _, at := range []string{documents, boardPacks} {
			root := map[string]string{documents: b.Config.Documents, boardPacks: b.Config.BoardPacks}[at]
			if err := b.walk(ctx, archive, root, at, map[string]bool{}, archived, m); err != nil {
				return err
			}
		}
		return archive.Close()
	})
	part.Count, m.Files = len(archived), &part
	return archived, err
}

// walk goes through a directory, also where it is a link to another disk. been are the directories it has seen, as links can
// go round in circles.
func (b *Backup) walk(ctx context.Context, archive *tar.Writer, dir, at string, been map[string]bool, archived map[string]Part, m *Manifest) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if been[real] {
		return nil
	}
	been[real] = true
	entries, err := os.ReadDir(real)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, name := filepath.Join(real, entry.Name()), path.Join(at, entry.Name())
		about, err := os.Stat(file) // of what a link leads to
		switch {
		case errors.Is(err, fs.ErrNotExist):
			m.Vanished++
			continue
		case err != nil:
			return err
		case about.IsDir():
			if err := b.walk(ctx, archive, file, name, been, archived, m); err != nil {
				return err
			}
			continue
		case !about.Mode().IsRegular():
			m.NoFiles++
			continue
		}
		part, err := add(archive, file, name)
		if errors.Is(err, fs.ErrNotExist) {
			m.Vanished++
			continue
		}
		if err != nil {
			return err
		}
		archived[name] = part
	}
	return nil
}

func add(archive *tar.Writer, file, name string) (Part, error) {
	opened, err := os.Open(file) // #nosec G304 -- below the directories that the operator names
	if err != nil {
		return Part{}, err
	}
	defer func() { _ = opened.Close() }()
	about, err := opened.Stat()
	if err != nil {
		return Part{}, err
	}
	if err := archive.WriteHeader(&tar.Header{Name: name, Size: about.Size(), Mode: 0o640, ModTime: about.ModTime(), Typeflag: tar.TypeReg}); err != nil {
		return Part{}, err
	}
	copied := &measured{hash: sha256.New()}
	if _, err := io.CopyN(io.MultiWriter(archive, copied), opened, about.Size()); err != nil { // files are written once and never changed
		return Part{}, fmt.Errorf("read %s: %w", file, err)
	}
	return Part{Size: copied.size, SHA256: hex.EncodeToString(copied.hash.Sum(nil))}, nil
}

func bytesOf(n int64) string {
	size, units := float64(n), []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for ; size >= 1024 && i < len(units)-1; i++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %s", size, units[i])
}
