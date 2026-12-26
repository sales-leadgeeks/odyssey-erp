// Package backup copies the database and the files of an installation to storage of the S3 kind, encrypted for a key
// whose private half is not on the server, and brings them back. cmd/odyssey-backup is the program; how it is installed
// and used is in docs/guides/backup-and-restore.md.
package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
)

// Kinds of backups, and how long each is kept.
const (
	Hourly  = "hourly"  // the database
	Daily   = "daily"   // the database and the files
	Monthly = "monthly" // the same, made with the first daily one of a month
)

const day = 24 * time.Hour

// Kept is for how long a backup is there, and Late is how old the newest may be before somebody is told.
var (
	Kept = map[string]time.Duration{Hourly: 7 * day, Daily: 90 * day, Monthly: 365 * day}
	Late = map[string]time.Duration{Hourly: 2 * time.Hour, Daily: 32 * time.Hour, Monthly: 32 * day}
)

// Config is where backups go and what they hold. The database is named as for every program of PostgreSQL: PGHOST,
// PGDATABASE, PGUSER, PGPASSFILE and so on. No password is ever part of a command.
type Config struct {
	Endpoint, Region, Bucket, Prefix string // the storage; its keys come as AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY
	Recipients                       []age.Recipient
	Documents, BoardPacks            string // directories
	Prune                            bool
	NewerTools                       bool   // pg_dump may be of a later version than the server
	KnownLost                        string // file with the names of files that are known to be lost, one in a line
	PartMB                           int    // of an upload, if the storage wants parts of the same size
	Mail                             Mail
}

// Mail is how somebody is told.
type Mail struct{ Host, Port, From, To, User, Password string }

// FromEnv reads the configuration, and says all that is wrong with it at once.
func FromEnv() (Config, error) {
	c := Config{
		Endpoint: os.Getenv("BACKUP_S3_ENDPOINT"), Region: os.Getenv("BACKUP_S3_REGION"), Bucket: os.Getenv("BACKUP_S3_BUCKET"), Prefix: strings.Trim(os.Getenv("BACKUP_S3_PREFIX"), "/"),
		Documents: os.Getenv("BACKUP_DOCUMENTS_DIR"), BoardPacks: os.Getenv("BACKUP_BOARD_PACKS_DIR"), Prune: os.Getenv("BACKUP_PRUNE") == "yes",
		NewerTools: os.Getenv("BACKUP_PG_DUMP_NEWER") == "yes", KnownLost: os.Getenv("BACKUP_KNOWN_LOST_FILE"),
		Mail: Mail{Host: os.Getenv("BACKUP_SMTP_HOST"), Port: os.Getenv("BACKUP_SMTP_PORT"), From: os.Getenv("BACKUP_SMTP_FROM"), To: os.Getenv("BACKUP_SMTP_TO"), User: os.Getenv("BACKUP_SMTP_USER"), Password: os.Getenv("BACKUP_SMTP_PASSWORD")},
	}
	if c.Region == "" {
		c.Region = "us-east-1" // what storage without regions expects
	}
	if c.Prefix != "" {
		c.Prefix += "/"
	}
	var wrong []error
	if text := os.Getenv("BACKUP_S3_PART_MB"); text != "" {
		var err error
		if c.PartMB, err = strconv.Atoi(text); err != nil || c.PartMB < 5 || c.PartMB > 5000 {
			wrong = append(wrong, errors.New("BACKUP_S3_PART_MB has to be between 5 and 5000"))
		}
	}
	if c.Bucket == "" {
		wrong = append(wrong, errors.New("BACKUP_S3_BUCKET is not set"))
	}
	if strings.HasPrefix(c.Endpoint, "http://") && os.Getenv("BACKUP_S3_PLAIN_HTTP") != "yes" {
		wrong = append(wrong, errors.New("BACKUP_S3_ENDPOINT has to begin with https://"))
	}
	for _, text := range strings.Fields(os.Getenv("BACKUP_AGE_RECIPIENTS")) {
		if strings.HasPrefix(strings.ToUpper(text), "AGE-SECRET-KEY-") {
			return c, errors.New("BACKUP_AGE_RECIPIENTS holds a private key: remove it from this server and make a new pair; only the public key (age1…) belongs here")
		}
		recipient, err := age.ParseX25519Recipient(text)
		if err != nil {
			wrong = append(wrong, fmt.Errorf("BACKUP_AGE_RECIPIENTS: %w", err))
			continue
		}
		c.Recipients = append(c.Recipients, recipient)
	}
	return c, errors.Join(wrong...)
}

// where a file of the application is on this server.
func (c Config) where(file namedFile) string {
	if below, ours := strings.CutPrefix(file.at, documents+"/"); ours {
		return filepath.Join(c.Documents, filepath.FromSlash(below))
	}
	return filepath.Join(c.BoardPacks, filepath.FromSlash(strings.TrimPrefix(file.at, boardPacks+"/")))
}

// complete refuses to make backups that nobody could read, or that leave files out in silence.
func (c Config) complete(kind string) error {
	if Kept[kind] == 0 {
		return fmt.Errorf("there is no backup of the kind %q: hourly or daily", kind)
	}
	if len(c.Recipients) == 0 {
		return errors.New("BACKUP_AGE_RECIPIENTS is not set: nothing is stored without encryption")
	}
	if kind != Hourly && (c.Documents == "" || c.BoardPacks == "") {
		return errors.New("BACKUP_DOCUMENTS_DIR and BACKUP_BOARD_PACKS_DIR have to name the directories of the application (DOCUMENT_STORAGE_DIR and BOARD_PACK_STORAGE)")
	}
	return nil
}
