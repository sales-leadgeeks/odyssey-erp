package documents

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrAttachedGone = errors.New("documents: no such file on this record")
	ErrAttachedMany = errors.New("documents: record has as many files as a page can show")
	ErrEmptyFile    = errors.New("documents: file is empty")
	ErrRecordGone   = errors.New("documents: the record is gone")
)

func init() {
	shared.RegisterUserSafeMessage(ErrAttachedGone, "Berkas ini tidak ada di catatan ini / This record has no such file")
	shared.RegisterUserSafeMessage(ErrAttachedMany, "Catatan ini sudah memiliki 100 berkas / This record has 100 files already")
	shared.RegisterUserSafeMessage(ErrClassificationNotFound, "Klasifikasi tidak ditemukan / The classification was not found")
	shared.RegisterUserSafeMessage(ErrRecordGone, "Catatan ini sudah tidak ada: saldo awal yang membuatnya telah dibatalkan / This record is gone: the opening balances that made it were undone")
	shared.RegisterUserSafeMessage(ErrEmptyFile, "Berkas ini kosong / The file is empty")
}

const mostAttached = 100

// Record is a record of another module that has files. Who may see or change it is for the caller to ask.
type Record struct {
	CompanyID int64
	Kind      string // as document_links names it
	ID        int64
	Entity    string // as the audit trail names it
}

// Attached is a file of a record.
type Attached struct {
	ID   int64 // of the link
	Name string
	Size int64
	By   string
	At   time.Time
	Gone bool // disposed of
}

// AttachedTo lists the files of a record.
func (s *Service) AttachedTo(ctx context.Context, record Record) ([]Attached, error) {
	rows, err := s.repo.pool.Query(ctx, `SELECT l.id,d.title,b.size_bytes,COALESCE(NULLIF(u.name,''),u.email),l.created_at,v.disposed_at IS NOT NULL
		FROM document_links l JOIN document_versions v ON v.id=l.document_version_id JOIN documents d ON d.id=v.document_id JOIN storage_blobs b ON b.id=v.blob_id JOIN users u ON u.id=l.created_by
		WHERE l.company_id=$1 AND l.target_module=$2 AND l.target_id=$3 AND l.removed_at IS NULL ORDER BY l.id`, record.CompanyID, record.Kind, record.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Attached])
}

// attach links a new version to a record, in the transaction that creates the version.
func (s *Service) attach(ctx context.Context, tx pgx.Tx, record Record, version DocumentVersion, name string, actorID int64) error {
	if err := shared.FirstTime(ctx, tx); err != nil {
		return err
	}
	// One after the other, or two would both be the hundredth.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('files:'||$1::text,$2))`, record.Kind, record.ID); err != nil {
		return err
	}
	// Undoing the opening balances of a company removes the records that they made. It looks for files first and holds the
	// opening, so a file waits for it, and then its record may be gone.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM company_openings WHERE company_id=$1 AND status='POSTED' FOR SHARE`, record.CompanyID); err != nil {
		return err
	}
	var there bool
	if err := tx.QueryRow(ctx, `SELECT CASE $2::text WHEN 'ar-invoice' THEN EXISTS (SELECT 1 FROM ar_invoices WHERE id=$3 AND company_id=$1) WHEN 'ap-invoice' THEN EXISTS (SELECT 1 FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$3 AND COALESCE(i.company_id,s.company_id)=$1)
		WHEN 'fixed-asset' THEN EXISTS (SELECT 1 FROM fixed_assets WHERE id=$3 AND company_id=$1) ELSE TRUE END`, record.CompanyID, record.Kind, record.ID).Scan(&there); err != nil {
		return err
	}
	if !there {
		return ErrRecordGone
	}
	added, err := tx.Exec(ctx, `INSERT INTO document_links(company_id,document_version_id,target_module,target_id,target_company_id,link_type,created_by)
		SELECT $1,$2,$3::text,$4,$1,'ATTACHMENT',$5 WHERE (SELECT COUNT(*) FROM document_links WHERE company_id=$1 AND target_module=$3::text AND target_id=$4 AND removed_at IS NULL)<$6`,
		record.CompanyID, version.ID, record.Kind, record.ID, actorID, mostAttached)
	if err != nil {
		return err
	}
	if added.RowsAffected() == 0 {
		return ErrAttachedMany
	}
	return s.recordFile(ctx, tx, record, actorID, "files.attached", map[string]any{"file": name, "version_id": version.ID})
}

func (s *Service) recordFile(ctx context.Context, tx pgx.Tx, record Record, actorID int64, action string, meta map[string]any) error {
	meta["company_id"] = record.CompanyID
	return shared.NewAuditLogger(s.repo.pool).RecordTx(ctx, tx, shared.AuditLog{ActorID: actorID, Action: action, Entity: record.Entity, EntityID: strconv.FormatInt(record.ID, 10), Meta: meta})
}

// Attach keeps a file as a document of its own and links it to a record. classificationID zero is what uploads get
// otherwise. When the file is refused or cannot be stored, nothing of it is left.
func (s *Service) Attach(ctx context.Context, record Record, actorID, classificationID int64, name, mimeType string, size int64, file io.Reader) error {
	if size <= 0 {
		return ErrEmptyFile
	}
	name = fileName(name)
	if err := s.Prepare(ctx, record.CompanyID, actorID); err != nil {
		return err
	}
	if classificationID == 0 {
		if err := s.repo.pool.QueryRow(ctx, `SELECT id FROM document_classifications WHERE company_id=$1 AND active ORDER BY code='INTERNAL' DESC,sort_order,id LIMIT 1`, record.CompanyID).Scan(&classificationID); errors.Is(err, pgx.ErrNoRows) {
			return ErrClassificationNotFound
		} else if err != nil {
			return err
		}
	}
	if _, err := s.repo.pool.Exec(ctx, `INSERT INTO document_categories(company_id,code,name,created_by) VALUES($1,'ATTACHMENT','Attachments',$2) ON CONFLICT DO NOTHING`, record.CompanyID, actorID); err != nil {
		return err
	}
	var category int64
	if err := s.repo.pool.QueryRow(ctx, `SELECT id FROM document_categories WHERE company_id=$1 AND code='ATTACHMENT' ORDER BY id LIMIT 1`, record.CompanyID).Scan(&category); err != nil {
		return err
	}
	_, err := s.CreateWithFile(ctx, CreateDocumentRequest{CompanyID: record.CompanyID, Title: name, CategoryID: category, ClassificationID: classificationID, OwnerID: actorID, ActorID: actorID, record: &record}, file, size, mimeType, name, name)
	return err
}

// fileName is a name as pages can show it, of at most 200 letters with its ending.
func fileName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, filepath.Base(strings.ReplaceAll(name, `\`, "/"))))
	if letters := []rune(name); len(letters) > 200 {
		ending := []rune(filepath.Ext(name))
		if len(ending) > 20 {
			ending = nil
		}
		name = string(letters[:200-len(ending)]) + string(ending)
	}
	if name == "" || name == "." || name == "/" {
		return "file"
	}
	return name
}

// OpenAttached opens a file of a record. That somebody has opened it is recorded as for any download.
func (s *Service) OpenAttached(ctx context.Context, record Record, id, actorID int64, ipAddress, userAgent string) (file io.ReadCloser, name, contentType string, err error) {
	var version int64
	err = s.repo.pool.QueryRow(ctx, `SELECT v.id,d.title FROM document_links l JOIN document_versions v ON v.id=l.document_version_id JOIN documents d ON d.id=v.document_id
		WHERE l.id=$1 AND l.company_id=$2 AND l.target_module=$3 AND l.target_id=$4 AND l.removed_at IS NULL`, id, record.CompanyID, record.Kind, record.ID).Scan(&version, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", "", ErrAttachedGone
	}
	if err != nil {
		return nil, "", "", err
	}
	file, _, contentType, err = s.DownloadVersion(ctx, record.CompanyID, version, actorID, ipAddress, userAgent)
	return file, name, contentType, err
}

// usedElsewhere says that version v of document d, which link $1 put on a record, is more than the file of that record.
const usedElsewhere = `(d.status<>'DRAFT' OR v.status<>'DRAFT'
	OR EXISTS (SELECT 1 FROM document_versions o WHERE o.document_id=d.id AND o.id<>v.id)
	OR EXISTS (SELECT 1 FROM document_links o WHERE o.document_version_id=v.id AND o.id<>$1 AND o.removed_at IS NULL)
	OR EXISTS (SELECT 1 FROM hr_expense_claims c WHERE c.document_id=d.id)
	OR EXISTS (SELECT 1 FROM document_signatures g WHERE g.document_version_id=v.id)
	OR EXISTS (SELECT 1 FROM document_comments c WHERE c.document_version_id=v.id)
	OR EXISTS (SELECT 1 FROM disposition_requests q WHERE q.document_version_id=v.id AND q.status IN ('PENDING','APPROVED')))`

// Removal is what became of a file that was taken off a record.
type Removal int

const (
	FileDeleted Removal = iota
	FileKept            // it has to be, or is used elsewhere
	FileGone            // disposed of before
)

// Detach takes a file off a record. The file itself goes too, unless a legal hold or a policy keeps it, or somebody uses
// it in another place.
func (s *Service) Detach(ctx context.Context, record Record, id, actorID int64, reason string) (fate Removal, err error) {
	if reason = strings.TrimSpace(reason); utf8.RuneCountInString(reason) > 500 {
		return fate, ErrTextTooLong
	}
	err = pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		// In the order of disposals: a hold that is being placed covers the file, or comes after it has gone.
		if err := oneAtATime(ctx, tx, record.CompanyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM documents d WHERE d.company_id=$2 AND d.id=(SELECT v.document_id FROM document_links l JOIN document_versions v ON v.id=l.document_version_id WHERE l.id=$1 AND l.company_id=$2) FOR UPDATE`, id, record.CompanyID); err != nil {
			return err
		}
		var version, document int64
		var name, key, checksum string
		err := tx.QueryRow(ctx, `UPDATE document_links l SET removed_at=NOW(),removed_by=$5,removed_reason=$6 FROM document_versions v,documents d,storage_blobs b
			WHERE l.id=$1 AND l.company_id=$2 AND l.target_module=$3 AND l.target_id=$4 AND l.removed_at IS NULL AND v.id=l.document_version_id AND d.id=v.document_id AND b.id=v.blob_id
			RETURNING v.id,d.id,d.title,b.storage_key,COALESCE(b.checksum_sha256,'')`, id, record.CompanyID, record.Kind, record.ID, actorID, reason).Scan(&version, &document, &name, &key, &checksum)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAttachedGone
		}
		if err != nil {
			return err
		}
		if err := s.schedule(ctx, tx, record.CompanyID, version); err != nil { // a policy can be younger than the last night
			return err
		}
		var keeps, gone, shares bool
		if err := tx.QueryRow(ctx, `SELECT document_version_held(v.id) OR document_version_kept(v.id) OR `+usedElsewhere+`,v.disposed_at IS NOT NULL,
				EXISTS (SELECT 1 FROM document_versions o WHERE o.blob_id=v.blob_id AND o.id<>v.id AND o.disposed_at IS NULL)
			FROM document_versions v JOIN documents d ON d.id=v.document_id WHERE v.id=$2 AND v.company_id=$3 FOR UPDATE OF v`, id, version, record.CompanyID).Scan(&keeps, &gone, &shares); err != nil {
			return err
		}
		switch {
		case gone:
			fate = FileGone
		case keeps:
			fate = FileKept
		}
		if err := s.recordFile(ctx, tx, record, actorID, "files.removed", map[string]any{"file": name, "version_id": version, "reason": reason, "deleted": fate == FileDeleted}); err != nil || fate != FileDeleted {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE documents SET status='ARCHIVED',effective_to=NOW(),updated_by=$3,updated_at=NOW() WHERE id=$1 AND company_id=$2`, document, record.CompanyID, actorID); err != nil {
			return err
		}
		if err := s.recordTx(ctx, tx, actorID, "documents.disposed", record.CompanyID, document, map[string]any{"version_id": version, "sha256": checksum, "taken_off": record.Entity}); err != nil {
			return err
		}
		_, err = s.erase(ctx, tx, record.CompanyID, version, actorID, nil, map[bool]string{false: key}[shares])
		return err
	})
	return fate, err
}
