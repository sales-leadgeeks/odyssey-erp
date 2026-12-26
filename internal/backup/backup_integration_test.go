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
	i.store.part = 1 << 20 // several parts
	i.backup = New(Config{Recipients: []age.Recipient{key.Recipient()}, Documents: i.documents, BoardPacks: i.boardPacks}, i.store, i.say)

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
		_, err = conn.Exec(context.Background(), `DELETE FROM storage_blobs WHERE company_id=$1`, company)
		require.NoError(t, errors.Join(err, conn.Close(context.Background())))
	})
	i.id(`INSERT INTO storage_blobs(company_id,storage_key,storage_driver,size_bytes,checksum_sha256,created_by) VALUES($1,'ab/contract.pdf','local',$2,$3,$4) RETURNING id`, company, len(content), hex.EncodeToString(sum[:]), user)
	require.NoError(t, os.WriteFile(filepath.Join(i.boardPacks, "board-pack-1.pdf"), []byte("%PDF"), 0o600))
	sealed, err := shared.VaultWith("the right key").EncryptSecure("s3cret")
	require.NoError(t, err)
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
	require.Len(t, i.bucket.names("erp/hourly/"), 2, "the database and the manifest")
	require.Len(t, i.bucket.names("erp/daily/"), 2*3)
	require.Len(t, i.bucket.names("erp/monthly/"), 3, "with the first one of the month only")
	require.Empty(t, i.bucket.parts)
	require.NoError(t, Check(t.Context(), i.store, time.Now()))
	for name, object := range i.bucket.objects {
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
		"no such key":                      func(r *Restore) { r.From = "daily/2001-01-01T00-00-00Z" },
		"no identity matched":              func(r *Restore) { r.Identity = wrongKey },
		"--database has to name":           func(r *Restore) { r.Database = "odyssey" },
		"has files":                        func(r *Restore) { r.Documents = full },
		"name both directories":            func(r *Restore) { r.BoardPacks = "" },
		"an hourly backup has no files":    func(r *Restore) { r.From = i.last(Hourly) },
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
	for _, says := range []string{"1 of 1 document files are there and unchanged; 0 were missing", "0 of 0 board packs", "the master key opens all 1 sealed values", "tables have the rows that they had; 0 were too large"} {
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
	for _, says := range []string{"it is not what was uploaded", "does not open 1 of 1 sealed values", "do not belong to somebody"} {
		require.ErrorContains(t, err, says)
	}

	// Over something only when that is said. The files stay out of the way.
	require.NoError(t, restored.Close(t.Context()))
	onlyDatabase := func(r *Restore) { r.Documents, r.BoardPacks = "", "" }
	require.ErrorIs(t, run(onlyDatabase), ErrNotEmpty)
	require.NoError(t, run(func(r *Restore) { onlyDatabase(r); r.Overwrite = true }), "%s", i.said)
}

// TestAFileThatTheServerLost is said by the backup, and is no fault of the restored copy.
func TestAFileThatTheServerLost(t *testing.T) {
	i := newInstallation(t)
	require.NoError(t, os.Remove(i.document))
	require.ErrorContains(t, i.backup.Run(t.Context(), Daily), "1 files that the database names are missing or changed on this server, such as document file ab/contract.pdf")
	r := Restore{From: i.last(Daily), Identity: i.identity, Database: i.target(), Documents: t.TempDir(), BoardPacks: t.TempDir()}
	require.NoError(t, r.Run(t.Context(), i.store, i.say))
	require.Contains(t, i.said.String(), "1 were missing already when the backup was made")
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

	// A program that is not there, or fails in the middle, is an error and not a short backup.
	path := os.Getenv("PATH")
	tools := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tools, "pg_dump"), []byte("#!/bin/sh\necho half\necho 'out of memory' >&2\nexit 1\n"), 0o700)) // #nosec G306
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
