package documents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// Rights that an access entry gives or refuses. document_may in the database says
// what they mean together.
const (
	RightRead    = "READ"
	RightWrite   = "WRITE"
	RightApprove = "APPROVE"
	RightSign    = "SIGN"
	RightAdmin   = "ADMIN"
)

// Rights lists them for a form.
var Rights = []string{RightRead, RightWrite, RightApprove, RightSign, RightAdmin}

var (
	ErrOwnVersion        = errors.New("documents: the author does not approve their own version")
	ErrProof             = errors.New("documents: the signer has not proved who they are")
	ErrNotSignable       = errors.New("documents: version cannot be signed in this state")
	ErrNotPublishable    = errors.New("documents: version is not approved")
	ErrSignatureMissing  = errors.New("documents: classification asks for a signature")
	ErrSizeLimit         = errors.New("documents: size is more than the server accepts")
	ErrLastEntry         = errors.New("documents: entry is the one that restricts the document")
	ErrOlderVersion      = errors.New("documents: a newer version is in force")
	ErrNumbersTaken      = errors.New("documents: numbering rule gives numbers that are taken")
	ErrArchived          = errors.New("documents: document is archived")
	ErrFileType          = errors.New("documents: file type is not allowed for the classification")
	ErrFileSize          = errors.New("documents: file is larger than the classification allows")
	ErrClassificationNew = errors.New("documents: classification exists or its code is not valid")
)

func init() {
	for err, message := range map[error]string{
		ErrOwnVersion:        "Pembuat versi tidak meninjau versinya sendiri / The author of a version does not approve or refuse it",
		ErrProof:             "Password atau kode tidak tepat / The password or code is not right",
		ErrNotSignable:       "Hanya versi yang sedang ditinjau, disetujui, atau terbit yang ditandatangani / Only a version under review, approved or published is signed",
		ErrNotPublishable:    "Versi ini harus disetujui dahulu / This version has to be approved first",
		ErrSignatureMissing:  "Klasifikasi ini mewajibkan tanda tangan sebelum terbit / This classification asks for a signature before publishing",
		ErrSizeLimit:         "Ukuran maksimum melebihi batas server / The largest size is more than the server accepts",
		ErrLastEntry:         "Hanya entri ini yang membatasi dokumen; beri akses kepada orang lain dulu, atau hapus entri ini supaya terbuka bagi semua / Only this entry restricts the document; give somebody else access first, or remove the entry to open it to everybody",
		ErrOlderVersion:      "Versi yang lebih baru sudah berlaku / A newer version is in force already",
		ErrNumbersTaken:      "Aturan penomoran ini hanya menghasilkan nomor yang sudah dipakai / This numbering rule only gives numbers that are taken",
		ErrArchived:          "Dokumen ini diarsipkan; aktifkan lagi dahulu / This document is archived; bring it back first",
		ErrFileType:          "Jenis berkas ini tidak diizinkan untuk klasifikasinya / This type of file is not allowed for the classification",
		ErrFileSize:          "Berkas ini lebih besar dari yang diizinkan klasifikasinya / This file is larger than the classification allows",
		ErrClassificationNew: "Kode sudah dipakai atau tidak valid: huruf besar, angka, garis bawah / The code is in use or not valid: capital letters, digits, underscore",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Viewer is the user on whose behalf documents are read or changed.
type Viewer struct {
	UserID, CompanyID int64
	// Admin holds documents.admin: access entries do not apply to them, or a mistake
	// in one could not be corrected.
	Admin bool
}

// Control switches on what the profile v0.10-core leaves out, because its
// certification describes it so: access entries that count, authors who do not
// approve their own versions, and signers who prove who they are. rolesInCompany
// says that the profile reads roles in the company.
func (s *Service) Control(checker *signin.Checker, rolesInCompany bool) {
	s.checker, s.rolesInCompany = checker, rolesInCompany
}

// Controlled reports whether Control was called.
func (s *Service) Controlled() bool { return s.checker != nil }

// May reports whether the access entries let the viewer do something with a document
// of the company.
func (s *Service) May(ctx context.Context, viewer Viewer, documentID int64, right string) (bool, error) {
	if !s.Controlled() || viewer.Admin {
		return true, nil
	}
	var may bool
	err := s.repo.pool.QueryRow(ctx, `SELECT document_may(id,$2,$3,$4) FROM documents WHERE id=$1 AND company_id=$5`, documentID, viewer.UserID, right, s.rolesInCompany, viewer.CompanyID).Scan(&may)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return may, err
}

// everything reports whether lists show the viewer all documents of the company.
func (s *Service) everything(viewer Viewer) bool { return !s.Controlled() || viewer.Admin }

// Prepare gives a company what every document needs: a classification and a rule for
// numbers. Both can be changed; nothing is added where there is one.
func (s *Service) Prepare(ctx context.Context, companyID, actorID int64) error {
	if s.repo == nil || companyID <= 0 || actorID <= 0 {
		return errors.New("documents: company and actor are required")
	}
	if _, err := s.repo.pool.Exec(ctx, `INSERT INTO document_classifications(company_id,code,name,description,created_by)
		SELECT $1,'INTERNAL','Internal','Untuk karyawan / For employees',$2 WHERE NOT EXISTS (SELECT 1 FROM document_classifications WHERE company_id=$1) ON CONFLICT DO NOTHING`, companyID, actorID); err != nil {
		return err
	}
	_, err := s.repo.pool.Exec(ctx, `INSERT INTO document_numbering_rules(company_id,code,name,prefix,pattern,created_by)
		SELECT $1,'DEFAULT','Default','DOC','{PREFIX}-{YEAR}-{SEQ:05d}',$2 WHERE NOT EXISTS (SELECT 1 FROM document_numbering_rules WHERE company_id=$1 AND scope='COMPANY' AND active) ON CONFLICT DO NOTHING`, companyID, actorID)
	return err
}

var sequencePlace = regexp.MustCompile(`\{SEQ(?::0?(\d)d)?\}`)

// numberFrom fills the pattern of a numbering rule.
func (s *Service) numberFrom(pattern, prefix, suffix string, sequence int64) string {
	now := s.now()
	number := strings.NewReplacer("{PREFIX}", prefix, "{SUFFIX}", suffix, "{YEAR}", now.Format("2006"), "{YYYY}", now.Format("2006"), "{MONTH}", now.Format("01"), "{MM}", now.Format("01")).Replace(pattern)
	return sequencePlace.ReplaceAllStringFunc(number, func(place string) string {
		width, _ := strconv.Atoi(sequencePlace.FindStringSubmatch(place)[1])
		return fmt.Sprintf("%0*d", width, sequence)
	})
}

// LimitUploads says how large the server lets a form with a file be.
func (s *Service) LimitUploads(megabytes int64) { s.uploadMegabytes = megabytes }

// UploadMegabytes is the largest file of a classification, which cannot be more than
// the server accepts at all. limit is that of the classification in bytes, zero for
// none.
func (s *Service) UploadMegabytes(limit int64) float64 {
	server := float64(s.uploadMegabytes)
	if own := math.Round(float64(limit)/(1<<20)*100) / 100; limit > 0 && (own < server || server == 0) {
		return max(own, 0.01)
	}
	return server
}

// allowsFile checks a file against the rules of a classification.
func (s *Service) allowsFile(ctx context.Context, companyID, classificationID int64, name string, size int64) error {
	if !s.Controlled() {
		return nil
	}
	var extensions []string
	var limit *int64
	if err := s.repo.pool.QueryRow(ctx, `SELECT COALESCE(allowed_extensions,'{}'),max_size_bytes FROM document_classifications WHERE id=$1 AND company_id=$2`, classificationID, companyID).Scan(&extensions, &limit); err != nil {
		return err
	}
	if limit != nil && size > *limit {
		return ErrFileSize
	}
	extension := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	if len(extensions) > 0 && !slices.ContainsFunc(extensions, func(allowed string) bool {
		return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(allowed), "."), extension)
	}) {
		return ErrFileType
	}
	return nil
}

// SignProven signs a version after the signer has entered their password or a code
// of the second step again. The challenge proves that the request belongs to a page
// that the signer opened, and is good for one signature.
func (s *Service) SignProven(ctx context.Context, req SignDocumentRequest, credential string) (DocumentSignature, error) {
	if !s.Controlled() {
		return s.SignDocument(ctx, req)
	}
	if strings.TrimSpace(req.Meaning) == "" {
		return DocumentSignature{}, ErrSignatureMeaningRequired
	}
	err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) (err error) {
		req.authMethod, err = s.checker.Prove(ctx, tx, req.SignerID, credential)
		return err
	})
	if errors.Is(err, signin.ErrWrongPassword) || errors.Is(err, signin.ErrWrongCode) {
		return DocumentSignature{}, ErrProof
	}
	if err != nil {
		return DocumentSignature{}, err
	}
	return s.SignDocument(ctx, req)
}

// signable refuses a signature that the state of the version or document does not
// allow. It is asked while both are locked.
func (s *Service) signable(status Status, archived bool) error {
	switch {
	case !s.Controlled():
		return nil
	case archived:
		return ErrArchived
	case status != StatusUnderReview && status != StatusApproved && status != StatusPublished:
		return ErrNotSignable
	}
	return nil
}

// CreateWithFile creates a document together with its first version. When the file is
// refused or cannot be stored, there is no document either.
func (s *Service) CreateWithFile(ctx context.Context, req CreateDocumentRequest, file io.Reader, size int64, mimeType, name, summary string) (Document, error) {
	if err := s.allowsFile(ctx, req.CompanyID, req.ClassificationID, name, size); err != nil {
		return Document{}, err
	}
	doc, err := s.Create(ctx, req)
	if err != nil {
		return Document{}, err
	}
	_, err = s.UploadAndCreateVersion(ctx, file, size, mimeType, CreateVersionRequest{CompanyID: req.CompanyID, DocumentID: doc.ID, Description: summary, ActorID: req.ActorID, FileName: name, record: req.record})
	if err != nil {
		if _, cleanup := s.repo.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM documents d WHERE id=$1 AND company_id=$2 AND NOT EXISTS (SELECT 1 FROM document_versions v WHERE v.document_id=d.id)`, doc.ID, doc.CompanyID); cleanup != nil {
			return Document{}, errors.Join(err, cleanup)
		}
		return Document{}, err
	}
	return doc, nil
}

// Publish makes an approved version the one that is in force. The version before it
// is superseded.
func (s *Service) Publish(ctx context.Context, companyID, versionID, actorID int64) (Document, error) {
	var documentID int64
	err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		var documentStatus, status Status
		var approval, signature, signed, older bool
		// Locked in a statement of its own, so that the next sees what was published
		// while this one waited.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=$1 AND v.company_id=$2 FOR UPDATE OF d`, versionID, companyID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT d.id,d.status,v.status,c.requires_approval,c.requires_signature,EXISTS (SELECT 1 FROM document_signatures s WHERE s.document_version_id=v.id),
				EXISTS (SELECT 1 FROM document_versions n WHERE n.document_id=v.document_id AND n.version_number>v.version_number AND n.status IN ('PUBLISHED','EFFECTIVE'))
			FROM document_versions v JOIN documents d ON d.id=v.document_id JOIN document_classifications c ON c.id=d.classification_id
			WHERE v.id=$1 AND v.company_id=$2 FOR UPDATE OF v`, versionID, companyID).Scan(&documentID, &documentStatus, &status, &approval, &signature, &signed, &older)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrDocumentVersionNotFound
		case err != nil:
			return err
		case documentStatus == StatusArchived:
			return ErrArchived
		case older:
			return ErrOlderVersion
		case status != StatusApproved && (approval || status != StatusDraft):
			return ErrNotPublishable
		case signature && !signed:
			return ErrSignatureMissing
		}
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET status='ARCHIVED',superseded_at=NOW(),superseded_by_version_id=$2 WHERE document_id=$1 AND status IN ('PUBLISHED','EFFECTIVE')`, documentID, versionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET status='PUBLISHED',effective_at=NOW() WHERE id=$1`, versionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE documents SET status='PUBLISHED',current_version_id=$2,effective_from=COALESCE(effective_from,NOW()),updated_by=$3,updated_at=NOW() WHERE id=$1`, documentID, versionID, actorID); err != nil {
			return err
		}
		return s.recordTx(ctx, tx, actorID, "documents.published", companyID, documentID, map[string]any{"version_id": versionID})
	})
	if err != nil {
		return Document{}, err
	}
	return s.repo.GetDocument(ctx, companyID, documentID)
}

// SetArchived takes a document out of use, or brings it back as it was.
func (s *Service) SetArchived(ctx context.Context, companyID, documentID, actorID int64, archived bool) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		// Locked in a statement of its own, so that the next sees what was disposed of while this one waited.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM documents WHERE id=$1 AND company_id=$2 FOR UPDATE`, documentID, companyID); err != nil {
			return err
		}
		done, err := tx.Exec(ctx, `UPDATE documents d SET status=CASE WHEN $4 THEN 'ARCHIVED' WHEN EXISTS (SELECT 1 FROM document_versions v WHERE v.document_id=d.id AND v.status IN ('PUBLISHED','EFFECTIVE')) THEN 'PUBLISHED' ELSE 'DRAFT' END,
			effective_to=CASE WHEN $4 THEN NOW() END,updated_by=$3,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND (status='ARCHIVED')<>$4`, documentID, companyID, actorID, archived)
		if err != nil || done.RowsAffected() == 0 {
			return err
		}
		return s.recordTx(ctx, tx, actorID, map[bool]string{true: "documents.archived", false: "documents.restored"}[archived], companyID, documentID, nil)
	})
}

func (s *Service) recordTx(ctx context.Context, tx pgx.Tx, actorID int64, action string, companyID, documentID int64, meta map[string]any) error {
	if meta == nil {
		meta = map[string]any{}
	}
	meta["company_id"] = companyID
	return shared.NewAuditLogger(s.repo.pool).RecordTx(ctx, tx, shared.AuditLog{ActorID: actorID, Action: action, Entity: "document", EntityID: strconv.FormatInt(documentID, 10), Meta: meta})
}

// NewClassification is a classification to add.
type NewClassification struct {
	Code, Name, Description             string
	RequiresApproval, RequiresSignature bool
	Extensions                          []string // none allows every type
	MaxMegabytes                        int      // zero for no limit
}

var classificationCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,49}$`)

// AddClassification adds a classification to the company.
func (s *Service) AddClassification(ctx context.Context, companyID, actorID int64, in NewClassification) error {
	in.Code, in.Name = strings.ToUpper(strings.TrimSpace(in.Code)), strings.TrimSpace(in.Name)
	if !classificationCode.MatchString(in.Code) || in.Name == "" || len(in.Name) > 100 || in.MaxMegabytes < 0 {
		return ErrClassificationNew
	}
	var extensions []string
	for _, extension := range in.Extensions {
		if extension = strings.ToLower(strings.Trim(extension, " .")); extension != "" {
			extensions = append(extensions, extension)
		}
	}
	var limit *int64
	if in.MaxMegabytes < 0 || s.uploadMegabytes > 0 && int64(in.MaxMegabytes) > s.uploadMegabytes {
		return ErrSizeLimit
	}
	if in.MaxMegabytes > 0 {
		bytes := int64(in.MaxMegabytes) << 20
		limit = &bytes
	}
	added, err := s.repo.pool.Exec(ctx, `INSERT INTO document_classifications(company_id,code,name,description,requires_approval,requires_signature,allowed_extensions,max_size_bytes,created_by)
		VALUES($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, companyID, in.Code, in.Name, strings.TrimSpace(in.Description), in.RequiresApproval, in.RequiresSignature, extensions, limit, actorID)
	if err != nil {
		return err
	}
	if added.RowsAffected() == 0 {
		return ErrClassificationNew
	}
	return nil
}

// Principal is a user or role that an access entry can name.
type Principal struct {
	Type string // USER or ROLE
	ID   int64
	Name string
}

// Principals lists the people who work in the company, and the roles.
func (s *Service) Principals(ctx context.Context, companyID int64) ([]Principal, error) {
	rows, err := s.repo.pool.Query(ctx, `SELECT 'USER',u.id,COALESCE(NULLIF(u.name,'')||' <'||u.email||'>',u.email) FROM users u WHERE u.is_active AND EXISTS (
			SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND (a.valid_to IS NULL OR a.valid_to>NOW()))
		UNION ALL SELECT 'ROLE',id,name FROM roles ORDER BY 1 DESC,3,2`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Principal])
}

// Entry is an access entry on the page of a document, with names.
type Entry struct {
	ID                 int64
	Principal, Name    string
	Permission, Effect string
	Of                 string // the classification it comes from, if it is not of the document
	GrantedBy          string
	ExpiresAt          string
	Expired            bool
}

// Entries lists what applies to a document.
func (s *Service) Entries(ctx context.Context, companyID, documentID int64) ([]Entry, error) {
	rows, err := s.repo.pool.Query(ctx, `SELECT a.id,a.principal_type,COALESCE(CASE a.principal_type WHEN 'USER' THEN (SELECT email FROM users WHERE id=a.principal_id) WHEN 'ROLE' THEN (SELECT name FROM roles WHERE id=a.principal_id) END,'#'||a.principal_id),
			a.permission,a.effect,CASE WHEN a.document_id IS NULL THEN c.name ELSE '' END,g.email,COALESCE(TO_CHAR(a.expires_at AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI "UTC"'),''),COALESCE(a.expires_at<=NOW(),FALSE)
		FROM documents d JOIN document_acls a ON a.company_id=d.company_id AND (a.document_id=d.id OR a.document_id IS NULL AND a.classification_id=d.classification_id)
		JOIN users g ON g.id=a.granted_by LEFT JOIN document_classifications c ON c.id=a.classification_id
		WHERE d.id=$1 AND d.company_id=$2 ORDER BY a.document_id IS NULL,a.id`, documentID, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
}

// RemoveEntry removes an access entry of a document.
func (s *Service) RemoveEntry(ctx context.Context, companyID, documentID, entryID, actorID int64) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		var entry DocumentACL
		err := tx.QueryRow(ctx, `DELETE FROM document_acls WHERE id=$1 AND document_id=$2 AND company_id=$3 RETURNING principal_type,principal_id,permission,effect`, entryID, documentID, companyID).
			Scan(&entry.PrincipalType, &entry.PrincipalID, &entry.Permission, &entry.Effect)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidACL
		}
		if err != nil {
			return err
		}
		return s.recordTx(ctx, tx, actorID, "documents.access_removed", companyID, documentID, map[string]any{"principal_type": entry.PrincipalType, "principal_id": entry.PrincipalID, "permission": entry.Permission, "effect": entry.Effect})
	})
}

// SessionDocument returns the document that a collaboration session is about.
func (s *Service) SessionDocument(ctx context.Context, companyID, sessionID int64) (documentID int64, err error) {
	err = s.repo.pool.QueryRow(ctx, `SELECT v.document_id FROM doc_collaboration_sessions s JOIN document_versions v ON v.id=s.document_version_id WHERE s.id=$1 AND s.company_id=$2`, sessionID, companyID).Scan(&documentID)
	return documentID, err
}

// VersionPage is a version with what its row on the page needs.
type VersionPage struct {
	DocumentVersion
	StepID     int64  // the open step of a review, or zero
	Decision   string // the last decision, with its comment
	Signatures string
	Challenge  string // an open challenge of the viewer
	Own        bool   // the viewer wrote it
	Older      bool   // a newer version is in force
	Newest     bool
	Comments   int // that are not settled
}

// Versions lists the versions of a document, newest first.
func (s *Service) Versions(ctx context.Context, companyID, documentID, viewerID int64) ([]VersionPage, error) {
	versions, err := s.repo.ListDocumentVersions(ctx, ListVersionsFilter{CompanyID: companyID, DocumentID: documentID, Limit: 100})
	if err != nil {
		return nil, err
	}
	pages := make([]VersionPage, len(versions))
	newer := false // newest first
	for i, version := range versions {
		pages[i] = VersionPage{DocumentVersion: version, Own: version.CreatedBy == viewerID, Older: newer, Newest: i == 0}
		newer = newer || version.Status == StatusPublished || version.Status == "EFFECTIVE"
		err := s.repo.pool.QueryRow(ctx, `SELECT
			COALESCE((SELECT id FROM document_review_steps WHERE document_version_id=$1 AND company_id=$3 AND status='PENDING' ORDER BY step_order LIMIT 1),0),
			COALESCE((SELECT q.decision||' · '||u.email||COALESCE(' · '||NULLIF(q.comment,''),'') FROM document_review_decisions q JOIN document_review_steps t ON t.id=q.review_step_id JOIN users u ON u.id=q.reviewer_id WHERE t.document_version_id=$1 AND t.company_id=$3 ORDER BY q.id DESC LIMIT 1),''),
			COALESCE((SELECT STRING_AGG(u.email||': '||g.meaning,'; ' ORDER BY g.id) FROM document_signatures g JOIN users u ON u.id=g.signer_id WHERE g.document_version_id=$1 AND g.company_id=$3),''),
			COALESCE((SELECT challenge_id::text FROM document_signature_challenges WHERE document_version_id=$1 AND company_id=$3 AND signer_id=$2 AND NOT used AND expiry>NOW() ORDER BY id DESC LIMIT 1),''),
			(SELECT COUNT(*) FROM document_comments WHERE document_version_id=$1 AND company_id=$3 AND answers IS NULL AND settled_at IS NULL)`,
			version.ID, viewerID, companyID).Scan(&pages[i].StepID, &pages[i].Decision, &pages[i].Signatures, &pages[i].Challenge, &pages[i].Comments)
		if err != nil {
			return nil, err
		}
	}
	return pages, nil
}
