package backup

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Restore is what somebody wants back, and where to. The target is the database of PGDATABASE.
type Restore struct {
	From       string // the name of a backup, as List writes it; never "the last one"
	Identity   string // file with the private key
	Database   string // has to be the name of the target, so that nobody restores into another one by mistake
	Overwrite  bool   // the target has tables: they go
	Owner      string // role that owns the tables afterwards; that of the backup if empty
	Documents  string // empty directories, or none yet; "" leaves the files out
	BoardPacks string
	EnvFile    string // of the application, for the master key; "" leaves that check out
}

// ErrNotEmpty refuses to write over something.
var ErrNotEmpty = errors.New("backup: the target is not empty")

// Run brings a backup back and compares it with what the backup says of itself. Whatever does not fit is an error, also
// when the data is there.
func (r Restore) Run(ctx context.Context, s *Store, say func(string, ...any)) error {
	kind, when, _ := strings.Cut(r.From, "/")
	at, err := time.Parse(stamp, when)
	if err != nil || Kept[kind] == 0 {
		return fmt.Errorf("name the backup as the list does, such as daily/%s", stamp)
	}
	if _, err := s.find(ctx, kind, at); err != nil {
		return err
	}
	keys, err := os.ReadFile(r.Identity)
	if err != nil {
		return err
	}
	identities, err := age.ParseIdentities(strings.NewReader(string(keys)))
	if err != nil {
		return fmt.Errorf("read the private key: %w", err)
	}
	var m Manifest
	if _, err := s.open(ctx, r.From+"/"+manifestObject, identities, func(from io.Reader) error { return json.NewDecoder(from).Decode(&m) }); err != nil {
		return err
	}
	if m.Format != 1 {
		return fmt.Errorf("this program does not know the format %d", m.Format)
	}
	withFiles := r.Documents != "" || r.BoardPacks != ""
	switch {
	case withFiles && (r.Documents == "" || r.BoardPacks == ""):
		return errors.New("name both directories, that of the documents and that of the board packs, or none")
	case withFiles && m.Files == nil:
		return errors.New("an hourly backup has no files: take them from a daily one, and leave the directories out here")
	}
	say("%s: database %s at migration %d, PostgreSQL %s, tables of the role %s", r.From, m.Database, m.Migration, m.Server, m.Owner)
	tools, err := toolVersion(ctx, "pg_restore")
	if err != nil {
		return err
	}
	if tools < m.Tools {
		return fmt.Errorf("pg_restore is of version %d, and the dump was written by version %d: install that or a newer one", tools, m.Tools)
	}
	if withFiles { // before anything is changed
		for _, dir := range []string{r.Documents, r.BoardPacks} {
			if err := emptyDirectory(dir); err != nil {
				return err
			}
		}
	}
	if r.EnvFile != "" {
		if _, err := settingOf(r.EnvFile, "APP_MASTER_KEY"); err != nil {
			return err
		}
	}
	owner := r.Owner
	if owner == "" {
		owner = m.Owner
	}
	if r.Overwrite { // what is there goes only when it is certain that something comes in its place
		part, err := s.open(ctx, r.From+"/"+databaseObject, identities, func(io.Reader) error { return nil })
		if err != nil {
			return err
		}
		if part != (Part{Size: m.Dump.Size, SHA256: m.Dump.SHA256}) {
			return errors.New("the dump is not the one that the manifest names; nothing was changed")
		}
		say("the dump was read to its end, and is whole")
	}
	if err := r.prepare(ctx, owner); err != nil {
		return err
	}
	begun := time.Now()
	part, err := s.open(ctx, r.From+"/"+databaseObject, identities, func(from io.Reader) error {
		// Not in one transaction: the locks for all tables at once are more than a server has room for, and its other databases
		// would be refused theirs, among them the one that people still work with. Whoever may connect as the owner needs no
		// more rights than that.
		return run(exec.CommandContext(ctx, "pg_restore", "--no-password", "--no-owner", "--no-privileges", "--exit-on-error", "--role="+owner, "--dbname="+r.Database), nil, from) // #nosec G204 -- names, not a shell
	})
	if err == nil && part != (Part{Size: m.Dump.Size, SHA256: m.Dump.SHA256}) {
		err = errors.New("the dump is not the one that the manifest names")
	}
	if err != nil { // half a database is none
		return errors.Join(fmt.Errorf("restore the database: %w", err), r.clear(context.WithoutCancel(ctx), owner))
	}
	say("database restored in %.1f s", time.Since(begun).Seconds())
	if withFiles {
		begun = time.Now()
		part, err := s.open(ctx, r.From+"/"+filesObject, identities, r.extract)
		if err != nil {
			return fmt.Errorf("restore the files: %w", err)
		}
		if part != (Part{Size: m.Files.Size, SHA256: m.Files.SHA256}) {
			return errors.New("the files are not those that the manifest names")
		}
		say("%d files restored in %.1f s", m.Files.Count, time.Since(begun).Seconds())
	}
	begun = time.Now()
	err = Verify(ctx, Expected{Manifest: &m, Owner: owner, Documents: r.Documents, BoardPacks: r.BoardPacks, EnvFile: r.EnvFile}, say)
	say("compared in %.1f s", time.Since(begun).Seconds())
	return err
}

// open fetches an object and hands what it holds to read, which has to take all of it.
func (s *Store) open(ctx context.Context, key string, identities []age.Identity, read func(io.Reader) error) (Part, error) {
	body, err := s.get(ctx, key)
	if err != nil {
		return Part{}, err
	}
	defer func() { _ = body.Close() }()
	decrypted, err := age.Decrypt(bufio.NewReaderSize(body, 1<<20), identities...)
	if err != nil {
		return Part{}, fmt.Errorf("decrypt %s: %w", key, err)
	}
	plain := &measured{hash: sha256.New()}
	from := io.TeeReader(decrypted, plain)
	if err := read(from); err != nil {
		return Part{}, err
	}
	if _, err := io.Copy(io.Discard, from); err != nil { // the rest is authenticated as well
		return Part{}, fmt.Errorf("decrypt %s: %w", key, err)
	}
	return Part{Size: plain.size, SHA256: hex.EncodeToString(plain.hash.Sum(nil))}, nil
}

// prepare looks at the target, and empties it if that is wanted.
func (r Restore) prepare(ctx context.Context, owner string) error {
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var able *bool
	if err := conn.QueryRow(ctx, `SELECT (SELECT pg_has_role(CURRENT_USER,oid,'MEMBER') FROM pg_roles WHERE rolname=$1)`, owner).Scan(&able); err != nil {
		return err
	}
	if able == nil {
		return fmt.Errorf("there is no role %s here, to which the tables belong: create it, or name another with --owner", owner)
	}
	if !*able {
		return fmt.Errorf("the user of PGUSER may not act as %s: connect as that role", owner)
	}
	var database string
	var tables, others int
	if err := conn.QueryRow(ctx, `SELECT CURRENT_DATABASE(),(SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p','v','m','S') AND n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg\_%'),
			(SELECT COUNT(*) FROM pg_stat_activity WHERE datname=CURRENT_DATABASE() AND pid<>pg_backend_pid() AND backend_type='client backend')`).Scan(&database, &tables, &others); err != nil {
		return err
	}
	if r.Database == "" || r.Database != database {
		return fmt.Errorf("--database has to name the target, and PGDATABASE leads to %q", database)
	}
	if others > 0 {
		return fmt.Errorf("%d others are connected to %s: stop the application first", others, database)
	}
	if tables == 0 {
		return nil
	}
	if !r.Overwrite {
		return fmt.Errorf("%w: %s has %d tables. Restore into a new database, or say --overwrite to lose these", ErrNotEmpty, database, tables)
	}
	return empty(ctx, conn, owner)
}

// clear leaves nothing of a restore that failed.
func (r Restore) clear(ctx context.Context, owner string) error {
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	if err := empty(ctx, conn, owner); err != nil {
		return fmt.Errorf("a part of the backup is left in %s, remove it: %w", r.Database, err)
	}
	return nil
}

// empty drops all that a database holds. A few tables at a time: each takes locks until its transaction ends, and all at
// once are more than a server has room for.
func empty(ctx context.Context, conn *pgx.Conn, owner string) error {
	for {
		var some []string
		if err := conn.QueryRow(ctx, `SELECT ARRAY(SELECT FORMAT('%I.%I',schemaname,tablename) FROM pg_tables WHERE schemaname<>'information_schema' AND schemaname NOT LIKE 'pg\_%' ORDER BY 1 LIMIT 20)`).Scan(&some); err != nil {
			return err
		}
		if len(some) == 0 {
			break
		}
		if _, err := conn.Exec(ctx, "DROP TABLE "+strings.Join(some, ",")+" CASCADE"); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT nspname FROM pg_namespace WHERE nspname<>'information_schema' AND nspname NOT LIKE 'pg\_%'`)
		if err != nil {
			return err
		}
		schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, schema := range schemas {
			if _, err := tx.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "CREATE SCHEMA public AUTHORIZATION "+pgx.Identifier{owner}.Sanitize())
		return err
	})
}

func emptyDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return os.MkdirAll(dir, 0o750)
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%w: %s has files. Move them away, or name another directory", ErrNotEmpty, dir)
	}
	return nil
}

func (r Restore) extract(from io.Reader) error {
	roots := map[string]*os.Root{}
	for at, dir := range map[string]string{documents: r.Documents, boardPacks: r.BoardPacks} {
		root, err := os.OpenRoot(dir) // nothing is written outside of it, whatever an archive says
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		roots[at] = root
	}
	archive := tar.NewReader(from)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		at, name, _ := strings.Cut(header.Name, "/")
		root := roots[at]
		if root == nil || name == "" || header.Typeflag != tar.TypeReg {
			return fmt.Errorf("the archive has something that no backup writes: %q", header.Name)
		}
		if dir := path.Dir(name); dir != "." {
			if err := root.MkdirAll(dir, 0o750); err != nil {
				return err
			}
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, archive) // #nosec G110 -- an archive of our own, encrypted by us
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		if err := root.Chtimes(name, header.ModTime, header.ModTime); err != nil {
			return err
		}
	}
}

// Expected is what an installation is compared with.
type Expected struct {
	Manifest              *Manifest // nil compares nothing with a backup
	Owner                 string
	Documents, BoardPacks string
	EnvFile               string
}

// Verify compares the database of the environment and the files with what belongs together, and names all that does not.
func Verify(ctx context.Context, want Expected, say func(string, ...any)) error {
	conn, err := pgx.Connect(ctx, "")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var wrong []error
	complain := func(format string, args ...any) { wrong = append(wrong, fmt.Errorf(format, args...)) }

	migration, owner, err := state(ctx, conn)
	if err != nil {
		return err
	}
	say("migration %d, owner %s", migration, owner)
	if m := want.Manifest; m != nil {
		if migration != m.Migration {
			complain("the database is at migration %d, and the backup was at %d", migration, m.Migration)
		}
		rows, _, err := count(ctx, conn, m.Rows)
		if err != nil {
			return err
		}
		for name, n := range m.Rows {
			if got, there := rows[name]; !there || got != n {
				complain("%s has %d rows, and had %d", name, got, n)
			}
		}
		say("%d tables have the rows that they had; %d were too large to count", len(m.Rows), len(m.Skipped))
	}
	if want.Owner != "" {
		var strangers []string
		if err := conn.QueryRow(ctx, `SELECT ARRAY(SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','S','v','m') AND pg_get_userbyid(c.relowner)<>$1 ORDER BY 1)`, want.Owner).Scan(&strangers); err != nil {
			return err
		}
		if len(strangers) > 0 {
			complain("%d tables do not belong to %s: %s", len(strangers), want.Owner, strings.Join(strangers[:min(len(strangers), 5)], ", "))
		}
	}
	var lost []string
	if want.Manifest != nil {
		lost = slices.Concat(want.Manifest.Lost, want.Manifest.Disposed)
	}
	named, err := namedFiles(ctx, conn)
	if err != nil {
		return err
	}
	for _, look := range []struct{ dir, at, what string }{{want.Documents, documents, "document files"}, {want.BoardPacks, boardPacks, "board packs"}} {
		if look.dir == "" {
			continue
		}
		all, fine, known, said := 0, 0, 0, 0
		for _, file := range named {
			relative, ours := strings.CutPrefix(file.at, look.at+"/")
			if !ours {
				continue
			}
			all++
			sum, size, err := "", int64(0), errors.New("its name leads out of the directory")
			if below(file.at) {
				sum, size, err = digest(filepath.Join(look.dir, filepath.FromSlash(relative)))
			}
			if err == nil && !file.is(Part{Size: size, SHA256: sum}) {
				err = errors.New("it is not what the database describes")
			}
			switch {
			case err == nil:
				fine++
			case slices.Contains(lost, file.String()):
				known++
			default:
				if said++; said <= 5 {
					complain("%s: %w", file, err)
				}
			}
		}
		if said > 5 {
			complain("%d more %s are missing or changed", said-5, look.what)
		}
		say("%d of %d %s are there and unchanged; %d were missing already, or disposed of, when the backup was made", fine, all, look.what, known)
	}
	if want.EnvFile != "" {
		if err := keyOpens(ctx, conn, want.EnvFile, say, complain); err != nil {
			return err
		}
	} else {
		say("the master key was not tried: name the environment file of the application")
	}
	return errors.Join(wrong...)
}

// namedFile is a file that the database names: where it is in an archive, and what is known about it.
type namedFile struct {
	at, sum string
	size    int64 // or -1
}

func (f namedFile) String() string { return "file " + f.at }

func (f namedFile) is(got Part) bool {
	return (f.size < 0 || got.Size == f.size) && (f.sum == "" || strings.EqualFold(got.SHA256, f.sum))
}

// namedFiles returns the files on the disk that the database names, in order. The key of a document is its path below the
// directory, with that of the company; documents are always on the disk, whatever stands in storage_driver. Board packs may be
// in object storage, which is backed up by itself: their keys begin with board-packs/. Of a document that was disposed of the row
// stays, and the file does not.
func namedFiles(ctx context.Context, db querier) ([]namedFile, error) {
	rows, err := db.Query(ctx, `SELECT 'documents/'||storage_key,checksum_sha256,size_bytes FROM storage_blobs b
		WHERE NOT (EXISTS (SELECT 1 FROM document_versions v WHERE v.blob_id=b.id) AND NOT EXISTS (SELECT 1 FROM document_versions v WHERE v.blob_id=b.id AND v.disposed_at IS NULL))
		UNION SELECT 'board-packs/'||REGEXP_REPLACE(file_path,'^.*/',''),'',COALESCE(NULLIF(file_size,0),-1) FROM board_packs WHERE COALESCE(file_path,'')<>'' AND file_path NOT LIKE 'board-packs/%'`)
	if err != nil {
		return nil, err
	}
	named, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (f namedFile, err error) {
		err = row.Scan(&f.at, &f.sum, &f.size)
		if clean := path.Clean(f.at); below(clean) {
			f.at = clean
		}
		return f, err
	})
	slices.SortFunc(named, func(x, y namedFile) int { return strings.Compare(x.at, y.at) })
	return named, err
}

// below says whether a clean name stays in one of the two directories. The application writes no other.
func below(name string) bool {
	return path.Clean(name) == name && (strings.HasPrefix(name, documents+"/") || strings.HasPrefix(name, boardPacks+"/"))
}

func digest(file string) (sum string, size int64, err error) {
	opened, err := os.Open(file) // #nosec G304 -- below the directory that the operator names
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = opened.Close() }()
	hash := sha256.New()
	size, err = io.Copy(hash, opened)
	return hex.EncodeToString(hash.Sum(nil)), size, err
}

// sealed selects values that only the right master key opens, with what they are.
const sealed = `SELECT 'the secret of connection '||id,secret_ref FROM connector_connections WHERE secret_ref<>''
	UNION ALL SELECT 'the second step of user '||id,SUBSTRING(totp_secret FROM 4) FROM users WHERE totp_secret LIKE 'v1:%'`

func keyOpens(ctx context.Context, conn *pgx.Conn, file string, say func(string, ...any), complain func(string, ...any)) error {
	key, err := settingOf(file, "APP_MASTER_KEY")
	if err != nil {
		return err
	}
	if key == "" {
		complain("%s has no APP_MASTER_KEY", file)
		return nil
	}
	vault := shared.VaultWith(key)
	rows, err := conn.Query(ctx, sealed)
	if err != nil {
		return err
	}
	values, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ What, Text string }])
	if err != nil {
		return err
	}
	closed := slices.DeleteFunc(slices.Clone(values), func(v struct{ What, Text string }) bool {
		_, err := vault.DecryptSecure(v.Text)
		return err == nil
	})
	switch {
	case len(values) == 0:
		say("nothing in the database is sealed with a master key yet")
	case len(closed) > 0:
		complain("APP_MASTER_KEY of %s does not open %d of %d sealed values, such as %s: it is not the key of this database", file, len(closed), len(values), closed[0].What)
	default:
		say("the master key opens all %d sealed values", len(values))
	}
	return nil
}

// settingOf reads one line of an environment file as systemd does.
func settingOf(file, name string) (value string, err error) {
	text, err := os.ReadFile(file) // #nosec G304 -- named by the operator
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(text)) {
		if key, rest, found := strings.Cut(strings.TrimSpace(line), "="); found && strings.TrimSpace(key) == name {
			value = strings.TrimSpace(rest)
			if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
				value = value[1 : n-1]
			}
		}
	}
	return value, nil
}
