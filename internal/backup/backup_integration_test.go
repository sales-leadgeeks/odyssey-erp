//go:build integration

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// installation is a database with files, as an operator has it.
type installation struct {
	t                     *testing.T
	conn                  *pgx.Conn
	config                *pgx.ConnConfig
	documents, boardPacks string
	document, envFile     string
	identity              string
	bucket                *bucket
	store                 *Store
	backup                *Backup
	said                  *strings.Builder
}

func newInstallation(t *testing.T) *installation {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	config, err := pgx.ParseConfig(os.Getenv("PG_DSN"))
	require.NoError(t, err)
	i := &installation{t: t, config: config, documents: t.TempDir(), boardPacks: t.TempDir(), bucket: newBucket(t), said: &strings.Builder{}}
	// The password stands in a file, as on a server.
	password := filepath.Join(t.TempDir(), "pgpass")
	require.NoError(t, os.WriteFile(password, fmt.Appendf(nil, "*:*:*:%s:%s\n", config.User, config.Password), 0o600))
	for name, value := range map[string]string{"PGHOST": config.Host, "PGPORT": fmt.Sprint(config.Port), "PGUSER": config.User, "PGDATABASE": config.Database, "PGPASSFILE": password, "PGPASSWORD": "", "PGSSLMODE": "disable"} {
		t.Setenv(name, value)
	}
	i.conn, err = pgx.ConnectConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = i.conn.Close(t.Context()) })

	key, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	i.identity = filepath.Join(t.TempDir(), "key.txt")
	require.NoError(t, os.WriteFile(i.identity, []byte(key.String()+"\n"), 0o600))
	i.store = i.bucket.store(t)
	i.store.part = func(int32) int { return 1 << 20 }                                                                                                        // several parts
	i.backup = New(Config{Recipients: []age.Recipient{key.Recipient()}, Documents: i.documents, BoardPacks: i.boardPacks, NewerTools: true}, i.store, i.say) // the tools of this machine, tried here

	// A document, a board pack, and a secret under the master key.
	suffix := fmt.Sprint(time.Now().UnixNano())
	company := i.id(`INSERT INTO companies(code,name) VALUES($1,'Backup') RETURNING id`, "BK"+suffix)
	user := i.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, "backup-"+suffix+"@example.test")
	content := bytes.Repeat([]byte("the contract that was signed "), 100_000)
	sum := sha256.Sum256(content)
	i.document = filepath.Join(i.documents, fmt.Sprintf("company-%d", company), "ab", "contract.pdf")
	require.NoError(t, os.MkdirAll(filepath.Dir(i.document), 0o750))
	require.NoError(t, os.WriteFile(i.document, content, 0o600))
	t.Cleanup(func() { // the next test has files of its own
		conn, err := pgx.ConnectConfig(context.Background(), config)
		require.NoError(t, err)
		for _, table := range []string{"document_versions", "storage_blobs", "board_packs"} {
			_, err = conn.Exec(context.Background(), `DELETE FROM `+table+` WHERE company_id=$1`, company)
			require.NoError(t, err)
		}
		require.NoError(t, conn.Close(context.Background()))
	})
	i.id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,created_by) VALUES($1,'ab/contract.pdf','local',$2,$3,$4) RETURNING id`, company, len(content), hex.EncodeToString(sum[:]), user)
	require.NoError(t, os.WriteFile(filepath.Join(i.boardPacks, "board-pack-1.pdf"), []byte("%PDF"), 0o600))
	sealed, err := shared.VaultWith("the right key").EncryptSecure("s3cret")
	require.NoError(t, err)
	ledger := i.id(`WITH made AS (INSERT INTO periods(code,start_date,end_date) VALUES('2089-05','2089-05-01','2089-05-31') ON CONFLICT DO NOTHING RETURNING id)
		SELECT id FROM made UNION ALL SELECT id FROM periods WHERE start_date='2089-05-01' AND end_date='2089-05-31' LIMIT 1`)
	period := i.id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date) VALUES($1,$2,'May','2089-05-01','2089-05-31') RETURNING id`, ledger, company)
	template := i.id(`INSERT INTO board_pack_templates(name,sections,created_by) VALUES('Backup','[]',$1) RETURNING id`, user)
	for _, path := range []string{"/srv/somewhere/else/board-pack-1.pdf", "board-packs/in-object-storage.pdf"} {
		i.id(`INSERT INTO board_packs(company_id,template_id,period_id,status,generated_by,file_path,file_size) VALUES($1,$2,$3,'READY',$4,$5,4) RETURNING id`, company, template, period, user, path)
	}
	i.id(`INSERT INTO connector_connections(company_id,provider,type,name,status,secret_ref) VALUES($1,'mockpay','payment','Backup','healthy',$2) RETURNING id`, company, sealed)
	i.envFile = i.env("the right key")
	return i
}

func (i *installation) say(format string, args ...any) { fmt.Fprintf(i.said, format+"\n", args...) }

func (i *installation) env(key string) string {
	file := filepath.Join(i.t.TempDir(), ".env")
	require.NoError(i.t, os.WriteFile(file, []byte("# the application\nPG_DSN=x\nAPP_MASTER_KEY=\""+key+"\"\n"), 0o600))
	return file
}

func (i *installation) id(sql string, args ...any) (id int64) {
	i.t.Helper()
	require.NoError(i.t, i.conn.QueryRow(i.t.Context(), sql, args...).Scan(&id), sql)
	return id
}

// target makes a database to restore into, and has the programs use it.
func (i *installation) target() string {
	i.t.Helper()
	name := fmt.Sprintf("odyssey_restored_%d", time.Now().UnixNano())
	_, err := i.conn.Exec(i.t.Context(), `CREATE DATABASE `+name)
	require.NoError(i.t, err)
	i.t.Cleanup(func() {
		if conn, err := pgx.ConnectConfig(context.Background(), i.config); err == nil {
			_, _ = conn.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
			_ = conn.Close(context.Background())
		}
	})
	i.t.Setenv("PGDATABASE", name)
	return name
}

func (i *installation) last(kind string) string {
	i.t.Helper()
	all, err := i.store.List(i.t.Context(), kind)
	require.NoError(i.t, err)
	require.NotEmpty(i.t, all, kind)
	return all[0].Name()
}

// TestABackupComesBack: what was there is there again, on another machine, and what does not fit is named.
func TestABackupComesBack(t *testing.T) {
	i := newInstallation(t)
	require.NoError(t, i.backup.Run(t.Context(), Hourly))
	require.NoError(t, i.backup.Run(t.Context(), Daily))
	time.Sleep(1100 * time.Millisecond) // backups are named to the second
	require.NoError(t, i.backup.Run(t.Context(), Daily))
	require.Len(t, i.bucket.names("erp/hourly/"), 3, "the database, the manifest and the index")
	require.Len(t, i.bucket.names("erp/daily/"), 2*4)
	require.Len(t, i.bucket.names("erp/monthly/"), 4, "with the first one of the month only")
	require.Empty(t, i.bucket.parts)
	require.NoError(t, Check(t.Context(), i.store, time.Now()))
	for name, object := range i.bucket.objects {
		if strings.HasSuffix(name, indexObject) {
			require.Regexp(t, `^\{("[a-z.]+":\d+,?)+\}$`, string(object), "names of objects and their sizes, and nothing else")
			continue
		}
		require.True(t, bytes.HasPrefix(object, []byte("age-encryption.org/v1\n")), name)
		require.False(t, bytes.Contains(object, []byte("PGDMP")) || bytes.Contains(object, []byte("the contract that was signed")), name)
	}

	daily := i.last(Daily)
	wanted := i.id(`SELECT COUNT(*) FROM rbac_user_role_assignments`)
	database := i.target()
	restore := Restore{From: daily, Identity: i.identity, Database: database, Documents: filepath.Join(t.TempDir(), "documents"), BoardPacks: t.TempDir(), EnvFile: i.envFile}
	run := func(change func(r *Restore)) error {
		r := restore
		change(&r)
		return r.Run(t.Context(), i.store, i.say)
	}

	// What is refused, before anything is changed.
	stranger, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	wrongKey := filepath.Join(t.TempDir(), "other.txt")
	require.NoError(t, os.WriteFile(wrongKey, []byte(stranger.String()), 0o600))
	full := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(full, "somebody's"), nil, 0o600))
	for says, change := range map[string]func(r *Restore){
		"name the backup as the list does": func(r *Restore) { r.From = "latest" },
		"there is no backup daily/2001":    func(r *Restore) { r.From = "daily/2001-01-01T00-00-00Z" },
		"no identity matched":              func(r *Restore) { r.Identity = wrongKey },
		"--database has to name":           func(r *Restore) { r.Database = "odyssey" },
		"has files":                        func(r *Restore) { r.Documents = full },
		"name both directories":            func(r *Restore) { r.BoardPacks = "" },
		"an hourly backup has no files":    func(r *Restore) { r.From = i.last(Hourly) },
		"no such file or directory":        func(r *Restore) { r.EnvFile = "/nowhere/.env" },
	} {
		err := run(change)
		require.ErrorContains(t, err, says)
	}
	other, err := pgx.Connect(t.Context(), "")
	require.NoError(t, err)
	require.ErrorContains(t, run(func(*Restore) {}), "stop the application first")
	var tables int
	require.NoError(t, other.QueryRow(t.Context(), `SELECT COUNT(*) FROM pg_tables WHERE schemaname='public'`).Scan(&tables))
	require.Zero(t, tables)
	require.NoError(t, other.Close(t.Context()))

	i.said.Reset()
	require.NoError(t, run(func(*Restore) {}), "%s", i.said)
	for _, says := range []string{"1 of 1 document files are there and unchanged; 0 were missing", "1 of 1 board packs", "the master key opens all 1 sealed values", "tables have the rows that they had; 0 were too large"} {
		require.Contains(t, i.said.String(), says)
	}
	restored, err := pgx.Connect(t.Context(), "")
	require.NoError(t, err)
	var got int64
	require.NoError(t, restored.QueryRow(t.Context(), `SELECT COUNT(*) FROM rbac_user_role_assignments`).Scan(&got))
	require.Equal(t, wanted, got)
	require.FileExists(t, filepath.Join(restore.BoardPacks, "board-pack-1.pdf"))

	// Afterwards the comparison finds what is wrong.
	files, err := filepath.Glob(filepath.Join(restore.Documents, "company-*", "ab", "contract.pdf"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.WriteFile(files[0], []byte("something else"), 0o600))
	err = Verify(t.Context(), Expected{Documents: restore.Documents, EnvFile: i.env("another key"), Owner: "somebody"}, i.say)
	for _, says := range []string{"it is not what the database describes", "does not open 1 of 1 sealed values", "do not belong to somebody"} {
		require.ErrorContains(t, err, says)
	}

	// Over something only when that is said. The files stay out of the way.
	require.NoError(t, restored.Close(t.Context()))
	onlyDatabase := func(r *Restore) { r.Documents, r.BoardPacks = "", "" }
	require.ErrorIs(t, run(onlyDatabase), ErrNotEmpty)
	require.NoError(t, run(func(r *Restore) { onlyDatabase(r); r.Overwrite = true }), "%s", i.said)

	// What is there stays when there is nothing to put in its place: the dump is shorter, or not the one of the manifest.
	count := func() (tables int) {
		conn, err := pgx.Connect(t.Context(), "")
		require.NoError(t, err)
		require.NoError(t, conn.QueryRow(t.Context(), `SELECT COUNT(*) FROM pg_tables WHERE schemaname='public'`).Scan(&tables))
		require.NoError(t, conn.Close(t.Context()))
		return tables
	}
	before, key := count(), "erp/"+daily+"/"+databaseObject
	require.Positive(t, before)
	dump := i.bucket.objects[key]
	over := func() error { return run(func(r *Restore) { onlyDatabase(r); r.Overwrite = true }) }
	i.bucket.objects[key] = dump[:len(dump)*3/4]
	require.ErrorContains(t, over(), "bytes in the storage, and should have")
	broken := bytes.Clone(dump)
	broken[len(broken)/2] ^= 1
	i.bucket.objects[key] = broken
	require.Error(t, over())
	require.Equal(t, before, count())
}

// TestAFileThatTheServerLost is said by the backup until somebody writes it down, keeps nothing else from being made, and is no
// fault of the restored copy.
func TestAFileThatTheServerLost(t *testing.T) {
	i := newInstallation(t)
	require.NoError(t, os.Remove(i.document))
	i.backup.Config.Prune = true
	err := i.backup.Run(t.Context(), Daily)
	require.ErrorContains(t, err, "is complete, but the database names files that this server does not have")
	lines := strings.Split(err.Error(), "\n")
	require.Regexp(t, `^file documents/company-\d+/ab/contract\.pdf$`, lines[1])
	require.Contains(t, i.last(Monthly), Monthly, "it is made nevertheless")

	i.backup.Config.KnownLost = filepath.Join(t.TempDir(), "known-lost")
	require.NoError(t, os.WriteFile(i.backup.Config.KnownLost, []byte(lines[1]+"\n"), 0o600))
	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, i.backup.Run(t.Context(), Daily))
	require.Contains(t, i.said.String(), "1 files are known to be lost")

	r := Restore{From: i.last(Daily), Identity: i.identity, Database: i.target(), Documents: t.TempDir(), BoardPacks: t.TempDir()}
	require.NoError(t, r.Run(t.Context(), i.store, i.say))
	require.Contains(t, i.said.String(), "1 were missing already, or disposed of, when the backup was made")
}

// TestDirectoriesBehindLinks: a larger disk is often joined with a link, for all documents or for those of one company. What
// the database does not name stays out of the backup, wherever a link leads.
func TestDirectoriesBehindLinks(t *testing.T) {
	i := newInstallation(t)
	disk := t.TempDir()
	company := filepath.Base(filepath.Dir(filepath.Dir(i.document)))
	require.NoError(t, os.Rename(filepath.Join(i.documents, company), filepath.Join(disk, "moved")))
	require.NoError(t, os.Symlink(filepath.Join(disk, "moved"), filepath.Join(i.documents, company)))
	require.NoError(t, os.Symlink(i.documents, filepath.Join(i.documents, "round-in-circles")))
	require.NoError(t, os.Symlink(filepath.Join(disk, "moved"), filepath.Join(i.documents, "aktif")))
	require.NoError(t, os.Symlink("/proc", filepath.Join(i.documents, "somewhere-else")))
	link := filepath.Join(t.TempDir(), "documents")
	require.NoError(t, os.Symlink(i.documents, link))
	i.backup.Config.Documents = link
	require.NoError(t, i.backup.Run(t.Context(), Daily))
	require.Contains(t, i.said.String(), ": 2 files", "the contract and the board pack")
	r := Restore{From: i.last(Daily), Identity: i.identity, Database: i.target(), Documents: t.TempDir(), BoardPacks: t.TempDir()}
	require.NoError(t, r.Run(t.Context(), i.store, i.say))
	require.Contains(t, i.said.String(), "1 of 1 document files are there and unchanged")
	require.FileExists(t, filepath.Join(r.Documents, company, "ab", "contract.pdf"))
}

// TestPeopleWorkDuringABackup: what is uploaded after the dump belongs to the next backup, what is disposed of meanwhile is
// not lost, and of what was disposed of before only the row is there.
func TestPeopleWorkDuringABackup(t *testing.T) {
	i := newInstallation(t)
	blob := func(name string) int64 {
		content := []byte(name)
		sum := sha256.Sum256(content)
		file := filepath.Join(filepath.Dir(i.document), name)
		require.NoError(t, os.WriteFile(file, content, 0o600))
		return i.id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,created_by) SELECT company_id,'ab/'||$1,'local',$2,$3,created_by FROM storage_blobs WHERE storage_key='ab/contract.pdf' ORDER BY id DESC LIMIT 1 RETURNING id`, name, len(content), hex.EncodeToString(sum[:]))
	}
	dispose := func(blob int64, name string) {
		i.id(`WITH class AS (INSERT INTO document_classifications(company_id,code,name,created_by) SELECT company_id,$2,'Old',created_by FROM storage_blobs WHERE id=$1 RETURNING id,company_id,created_by),
			document AS (INSERT INTO documents(company_id,classification_id,document_number,title,owner_id,created_by,updated_by) SELECT company_id,id,$2,'Old',created_by,created_by,created_by FROM class RETURNING id,company_id,classification_id,created_by)
			INSERT INTO document_versions(company_id,document_id,classification_id,version_number,blob_id,status,created_by,disposed_at) SELECT company_id,id,classification_id,1,$1,'ARCHIVED',created_by,NOW() FROM document RETURNING id`, blob, name+fmt.Sprint(blob))
		require.NoError(t, os.Remove(filepath.Join(filepath.Dir(i.document), name)))
	}
	dispose(blob("long-ago.pdf"), "long-ago.pdf")
	meanwhile := blob("meanwhile.pdf")
	var once sync.Once
	i.bucket.refuse = func(r *http.Request) bool { // the dump is stored, and the files are not read yet
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") && strings.HasSuffix(r.URL.Path, filesObject) {
			once.Do(func() {
				dispose(meanwhile, "meanwhile.pdf")
				blob("uploaded.pdf")
			})
		}
		return false
	}
	require.NoError(t, i.backup.make(t.Context(), Daily))
	require.Contains(t, i.said.String(), "1 disposed of meanwhile")
	r := Restore{From: i.last(Daily), Identity: i.identity, Database: i.target(), Documents: t.TempDir(), BoardPacks: t.TempDir()}
	require.NoError(t, r.Run(t.Context(), i.store, i.say))
}

// TestHalfABackupIsNone: storage that stops, or a dump that cannot be made, leaves nothing that looks like a backup.
func TestHalfABackupIsNone(t *testing.T) {
	i := newInstallation(t)
	i.bucket.refuse = func(r *http.Request) bool { return r.URL.Query().Get("partNumber") == "2" }
	err := i.backup.Run(t.Context(), Hourly)
	require.ErrorContains(t, err, "store part 2")
	require.Empty(t, i.bucket.names(""))
	require.Empty(t, i.bucket.parts, "the parts that were stored are gone")

	i.bucket.refuse = func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, manifestObject) }
	require.Error(t, i.backup.Run(t.Context(), Hourly))
	require.Len(t, i.bucket.names(""), 1, "the dump")
	all, err := i.store.List(t.Context(), Hourly)
	require.NoError(t, err)
	require.Empty(t, all, "without a manifest it is no backup")
	require.ErrorContains(t, Check(t.Context(), i.store, time.Now()), "there is no hourly backup")
	i.bucket.refuse = nil

	// Storage that says yes, and keeps nothing.
	i.bucket.lose = manifestObject
	time.Sleep(1100 * time.Millisecond)
	require.ErrorContains(t, i.backup.Run(t.Context(), Hourly), "the storage does not have what was stored")
	i.bucket.lose = ""

	// What a later pg_dump writes may not go back.
	newer := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(newer, "pg_dump"), []byte("#!/bin/sh\necho 'pg_dump (PostgreSQL) 99.1'\n"), 0o700)) // #nosec G306
	t.Setenv("PATH", newer+":"+os.Getenv("PATH"))
	i.backup.Config.NewerTools = false
	require.ErrorContains(t, i.backup.Run(t.Context(), Hourly), "pg_dump is of version 99 and the server of")
	t.Setenv("PATH", strings.TrimPrefix(os.Getenv("PATH"), newer+":"))
	i.backup.Config.NewerTools = true

	// A program that is not there, or fails in the middle, is an error and not a short backup.
	path := os.Getenv("PATH")
	tools := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tools, "pg_dump"), []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo 'pg_dump (PostgreSQL) 1.0' && exit\necho half\necho 'out of memory' >&2\nexit 1\n"), 0o700)) // #nosec G306
	t.Setenv("PATH", tools+":"+path)
	require.ErrorContains(t, i.backup.Run(t.Context(), Hourly), "out of memory")
	t.Setenv("PATH", path)
	_, err = i.conn.Exec(t.Context(), `UPDATE schema_migrations SET dirty=TRUE`)
	require.NoError(t, err)
	defer func() { _, _ = i.conn.Exec(t.Context(), `UPDATE schema_migrations SET dirty=FALSE`) }()
	require.ErrorContains(t, i.backup.Run(t.Context(), Hourly), "has stopped half way")
	all, err = i.store.List(t.Context(), Hourly)
	require.NoError(t, errors.Join(err))
	require.Empty(t, all)
}
