package documents

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

// Service implements Document Management business logic.
type Service struct {
	repo         *Repository
	storage      storage.Storage
	now          func() time.Time
	ocrExtractor OCRExtractor

	checker        *signin.Checker // set by Control
	rolesInCompany bool

	uploadMegabytes int64 // see LimitUploads
}

// NewService constructs a Service instance.
func NewService(repo *Repository, storage storage.Storage) *Service {
	return &Service{repo: repo, storage: storage, now: time.Now, ocrExtractor: PlainTextOCRExtractor{}}
}

// WithNow overrides the clock for deterministic tests.
func (s *Service) WithNow(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// WithOCRExtractor replaces the default text extractor with a provider such
// as a Tesseract or cloud OCR adapter. The worker remains responsible for
// invoking it asynchronously.
func (s *Service) WithOCRExtractor(extractor OCRExtractor) {
	if extractor != nil {
		s.ocrExtractor = extractor
	}
}

// Create inserts a new document after validating inputs.
func (s *Service) Create(ctx context.Context, req CreateDocumentRequest) (Document, error) {
	if err := req.Validate(); err != nil {
		return Document{}, err
	}

	// Validate category exists and belongs to company
	category, err := s.repo.GetCategory(ctx, req.CategoryID)
	if err != nil {
		return Document{}, err
	}
	if category.CompanyID != req.CompanyID {
		return Document{}, fmt.Errorf("documents: category not owned by company")
	}

	// Validate classification exists and is active
	classification, err := s.repo.GetClassification(ctx, req.ClassificationID)
	if err != nil {
		return Document{}, err
	}
	if !classification.Active {
		return Document{}, fmt.Errorf("documents: classification not active")
	}

	if classification.CompanyID != req.CompanyID {
		return Document{}, ErrClassificationNotFound
	}
	if err := s.Prepare(ctx, req.CompanyID, req.ActorID); err != nil {
		return Document{}, err
	}
	var doc Document
	err = s.repo.InTx(ctx, func(tx *Repository) error {
		number, err := s.takeNumber(ctx, tx, req.CompanyID, req.CategoryID)
		if err != nil {
			return err
		}
		doc, err = tx.InsertDocument(ctx, req, number)
		return err
	})
	return doc, err
}

// takeNumber takes the next number of the rule for the category, or for the company,
// and passes over numbers that documents of another rule or an import have.
func (s *Service) takeNumber(ctx context.Context, tx *Repository, companyID, categoryID int64) (string, error) {
	rule, err := tx.queries.TakeDocumentSequence(ctx, sqlc.TakeDocumentSequenceParams{CompanyID: companyID, CategoryID: categoryID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNumberingRuleNotFound
	}
	if err != nil {
		return "", err
	}
	const batch = 1000
	size, last := int64(1), rule.Number+100*batch
	for first := rule.Number; first < last; first, size = first+size, batch {
		numbers := make([]string, size)
		for i := range numbers {
			numbers[i] = s.numberFrom(rule.Pattern, rule.Prefix.String, rule.Suffix.String, first+int64(i))
		}
		rows, err := tx.db.Query(ctx, `SELECT document_number FROM documents WHERE company_id=$1 AND document_number=ANY($2)`, companyID, numbers)
		if err != nil {
			return "", err
		}
		taken, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return "", err
		}
		free := slices.IndexFunc(numbers, func(number string) bool { return !slices.Contains(taken, number) })
		if free < 0 {
			if sequencePlace.FindString(rule.Pattern) == "" {
				break // the rule makes one number only
			}
			continue
		}
		if number := first + int64(free); number != rule.Number {
			if _, err := tx.db.Exec(ctx, `UPDATE document_numbering_rules SET sequence_current=$2 WHERE id=$1`, rule.ID, number+1); err != nil {
				return "", err
			}
		}
		return numbers[free], nil
	}
	return "", ErrNumbersTaken
}

// Get loads a single document.
func (s *Service) Get(ctx context.Context, id int64) (Document, error) {
	return s.repo.GetDocument(ctx, id)
}

// List returns documents filtered by company/category/classification/owner/status.
func (s *Service) List(ctx context.Context, filter ListFilter) ([]Document, error) {
	return s.repo.ListDocuments(ctx, filter, s.everything(filter.Viewer), s.rolesInCompany)
}

// Update updates a document's metadata.
func (s *Service) Update(ctx context.Context, id int64, req UpdateDocumentRequest) (Document, error) {
	if err := req.Validate(); err != nil {
		return Document{}, err
	}
	return s.repo.UpdateDocument(ctx, id, req)
}

// Delete archives a document (soft delete).
func (s *Service) Delete(ctx context.Context, id int64, actorID int64) error {
	return s.repo.DeleteDocument(ctx, id, actorID)
}

// =============================================================================
// Advanced Features (OCR, Collaboration, Search)
// =============================================================================

// InitiateOCRJob queues a document version for Optical Character Recognition (OCR) text extraction.
func (s *Service) InitiateOCRJob(ctx context.Context, companyID, versionID, blobID int64) (int64, error) {
	if companyID <= 0 || versionID <= 0 || blobID <= 0 {
		return 0, errors.New("documents: company, version, and blob ids are required")
	}
	version, err := s.repo.GetDocumentVersion(ctx, versionID)
	if err != nil {
		return 0, err
	}
	if version.CompanyID != companyID {
		return 0, errors.New("documents: document version does not belong to company")
	}
	if version.BlobID == nil || *version.BlobID != blobID {
		return 0, errors.New("documents: OCR blob does not belong to document version")
	}
	job := DocumentOCRJob{
		CompanyID:         companyID,
		DocumentVersionID: versionID,
		BlobID:            blobID,
		Status:            "PENDING",
	}

	jobID, err := s.repo.CreateOCRJob(ctx, job)
	if err != nil {
		return 0, fmt.Errorf("documents: failed to create OCR job: %w", err)
	}

	return jobID, nil
}

// StartCollaborationSession creates a real-time editing session token for a document.
func (s *Service) StartCollaborationSession(ctx context.Context, companyID, versionID, hostUserID int64) (string, error) {
	if companyID <= 0 || versionID <= 0 || hostUserID <= 0 {
		return "", errors.New("documents: company, version, and host user ids are required")
	}
	version, err := s.repo.GetDocumentVersion(ctx, versionID)
	if err != nil {
		return "", err
	}
	if version.CompanyID != companyID {
		return "", errors.New("documents: document version does not belong to company")
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("documents: generate collaboration token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(tokenBytes)

	session := DocumentCollaborationSession{
		CompanyID:         companyID,
		DocumentVersionID: versionID,
		SessionToken:      token,
		HostUserID:        hostUserID,
		Active:            true,
		ExpiresAt:         s.now().Add(24 * time.Hour), // 24-hour max session
	}

	_, err = s.repo.CreateCollaborationSession(ctx, session)
	if err != nil {
		return "", fmt.Errorf("documents: failed to start collaboration session: %w", err)
	}

	return token, nil
}

// UpdateSearchIndex indexes a document's metadata and OCR content for full-text search.
func (s *Service) UpdateSearchIndex(ctx context.Context, docID, docVersionID int64, title, content, keywords string) error {
	_, err := s.repo.IndexDocumentSearch(ctx, docID, docVersionID, title, content, keywords)
	if err != nil {
		return fmt.Errorf("documents: failed to index search content: %w", err)
	}
	return nil
}

// SearchDocumentsFullText searches the text of the documents that the viewer may read.
func (s *Service) SearchDocumentsFullText(ctx context.Context, viewer Viewer, query string, limit int) ([]Document, error) {
	if limit <= 0 {
		limit = 20
	}
	return s.repo.SearchDocumentsFullText(ctx, viewer, s.everything(viewer), s.rolesInCompany, query, int32(limit))
}

// CreateVersion creates a new version of a document.
func (s *Service) CreateVersion(ctx context.Context, req CreateVersionRequest) (DocumentVersion, error) {
	if err := req.Validate(); err != nil {
		return DocumentVersion{}, err
	}

	// Verify document exists and user has write access
	doc, err := s.repo.GetDocument(ctx, req.DocumentID)
	if err != nil {
		return DocumentVersion{}, err
	}
	if doc.CompanyID != req.CompanyID {
		return DocumentVersion{}, ErrDocumentNotFound
	}
	// document_versions.classification_id is NOT NULL; a version inherits the
	// document's classification unless the caller chose one.
	if req.ClassificationID == 0 {
		req.ClassificationID = doc.ClassificationID
	}

	if req.BlobID != nil {
		blob, err := s.repo.GetBlob(ctx, *req.BlobID)
		if err != nil {
			return DocumentVersion{}, err
		}
		if blob.CompanyID != doc.CompanyID {
			return DocumentVersion{}, fmt.Errorf("documents: blob not owned by document company")
		}
	}

	var version DocumentVersion
	err = s.repo.InTx(ctx, func(tx *Repository) error {
		// Two uploads at once get two numbers.
		var status Status
		if err := tx.db.QueryRow(ctx, `SELECT status FROM documents WHERE id=$1 FOR UPDATE`, req.DocumentID).Scan(&status); err != nil {
			return err
		}
		if status == StatusArchived && s.Controlled() {
			return ErrArchived
		}
		latest, err := tx.GetLatestVersion(ctx, req.DocumentID)
		if err != nil && !errors.Is(err, ErrDocumentVersionNotFound) {
			return err
		}
		if req.VersionNumber == 0 {
			req.VersionNumber = latest.VersionNumber + 1
		}
		if latest.VersionNumber >= req.VersionNumber {
			return ErrVersionConflict
		}
		if version, err = tx.InsertDocumentVersion(ctx, req); err != nil {
			return err
		}
		if status == StatusPublished {
			return nil // the published version stays in force
		}
		return tx.SetCurrentVersion(ctx, req.DocumentID, version.ID)
	})
	return version, err
}

// UploadAndCreateVersion uploads a file to object storage and creates a new document version.
func (s *Service) UploadAndCreateVersion(ctx context.Context, file io.Reader, size int64, mimeType string, req CreateVersionRequest) (DocumentVersion, error) {
	doc, err := s.repo.GetDocument(ctx, req.DocumentID)
	if err != nil {
		return DocumentVersion{}, err
	}
	if doc.CompanyID != req.CompanyID {
		return DocumentVersion{}, ErrDocumentNotFound
	}
	if err := s.allowsFile(ctx, doc.ClassificationID, req.FileName, size); err != nil {
		return DocumentVersion{}, err
	}

	// 1. Put object to storage
	key, err := s.storage.Put(ctx, storage.PutInput{
		Data:                file,
		Size:                size,
		CompanyID:           req.CompanyID,
		DeclaredContentType: mimeType,
		Classification:      "INTERNAL",
	})
	if err != nil {
		return DocumentVersion{}, fmt.Errorf("storage put: %w", err)
	}

	// 2. Stat object to get final checksum and metadata
	info, err := s.storage.Stat(ctx, key)
	if err != nil {
		s.discardBlob(ctx, req.CompanyID, 0, key)
		return DocumentVersion{}, fmt.Errorf("storage stat: %w", err)
	}

	// 3. Register blob in database
	blobID, err := s.repo.InsertBlob(ctx, CreateBlobRequest{
		CompanyID:           req.CompanyID,
		StorageKey:          key,
		StorageDriver:       "default",
		SizeBytes:           info.Size,
		ChecksumSha256:      info.ChecksumSHA256,
		DeclaredContentType: mimeType,
		DetectedContentType: info.ContentType,
		MalwareScanStatus:   "PENDING",
		CreatedBy:           req.ActorID,
	})
	if err != nil {
		s.discardBlob(ctx, req.CompanyID, 0, key)
		return DocumentVersion{}, fmt.Errorf("insert blob: %w", err)
	}

	// 4. Create the document version. If it is refused, undo the blob so no
	// orphan row or object remains.
	req.BlobID = &blobID
	version, err := s.CreateVersion(ctx, req)
	if err != nil {
		s.discardBlob(ctx, req.CompanyID, blobID, key)
		return DocumentVersion{}, err
	}
	return version, nil
}

// discardBlob removes a blob row and its stored object on a best-effort
// basis; failures are logged because the caller already has an error to
// report.
func (s *Service) discardBlob(ctx context.Context, companyID, blobID int64, key string) {
	// The user may have gone, which is why the upload failed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if blobID > 0 {
		if err := s.repo.DeleteBlob(ctx, blobID, companyID); err != nil {
			slog.WarnContext(ctx, "documents: discard blob row", slog.Int64("blob_id", blobID), slog.Any("error", err))
		}
	}
	if err := s.storage.Delete(ctx, key); err != nil {
		slog.WarnContext(ctx, "documents: discard blob object", slog.String("storage_key", key), slog.Any("error", err))
	}
}

// GetVersion loads a single document version.
func (s *Service) GetVersion(ctx context.Context, id int64) (DocumentVersion, error) {
	return s.repo.GetDocumentVersion(ctx, id)
}

// ListVersions returns versions for a document.
func (s *Service) ListVersions(ctx context.Context, filter ListVersionsFilter) ([]DocumentVersion, error) {
	return s.repo.ListDocumentVersions(ctx, filter)
}

// SetVersionStatus transitions a version's status.
func (s *Service) SetVersionStatus(ctx context.Context, versionID int64, status Status, actorID int64) (DocumentVersion, error) {
	if err := validateStatusTransition(status); err != nil {
		return DocumentVersion{}, err
	}
	return s.repo.SetVersionStatus(ctx, versionID, status, actorID)
}

// DownloadVersion opens a document version's file content. The DOWNLOAD
// access event is mandatory: if it cannot be recorded the reader is closed
// and the error returned, so no content leaves without an audit row.
// ipAddress may be a bare IP or host:port; userAgent is stored as given.
func (s *Service) DownloadVersion(ctx context.Context, versionID, actorID int64, ipAddress, userAgent string) (io.ReadCloser, string, string, error) {
	version, err := s.repo.GetDocumentVersion(ctx, versionID)
	if err != nil {
		return nil, "", "", err
	}

	if version.BlobID == nil {
		return nil, "", "", fmt.Errorf("documents: version has no associated file")
	}

	blob, err := s.repo.GetBlob(ctx, *version.BlobID)
	if err != nil {
		return nil, "", "", err
	}

	reader, err := s.storage.Get(ctx, blob.StorageKey)
	if err != nil {
		return nil, "", "", err
	}

	if err := s.repo.RecordAccessEvent(ctx, DocumentAccessEvent{
		CompanyID:         blob.CompanyID,
		DocumentVersionID: versionID,
		ActorID:           actorID,
		Action:            "DOWNLOAD",
		IPAddress:         ipAddress,
		UserAgent:         userAgent,
	}); err != nil {
		_ = reader.Close()
		return nil, "", "", fmt.Errorf("documents: record download: %w", err)
	}

	return reader, blob.StorageKey, blob.DeclaredContentType, nil
}

// AddACL adds an access control entry for a document of the request's
// company. Principal type is USER or ROLE, effect ALLOW (default) or DENY;
// the permission is one of Rights.
func (s *Service) AddACL(ctx context.Context, req CreateACLRequest) (DocumentACL, error) {
	req.PrincipalType = strings.ToUpper(strings.TrimSpace(req.PrincipalType))
	req.Permission = strings.ToUpper(strings.TrimSpace(req.Permission))
	req.Effect = strings.ToUpper(strings.TrimSpace(req.Effect))
	if req.Effect == "" {
		req.Effect = "ALLOW"
	}
	switch {
	case req.CompanyID <= 0 || req.GrantedBy <= 0:
		return DocumentACL{}, ErrInvalidACL
	case req.DocumentID == nil || *req.DocumentID <= 0:
		return DocumentACL{}, ErrInvalidACL
	case req.PrincipalType != "USER" && req.PrincipalType != "ROLE":
		return DocumentACL{}, ErrInvalidACL
	case req.PrincipalID == nil || *req.PrincipalID <= 0:
		return DocumentACL{}, ErrInvalidACL
	case !slices.Contains(Rights, req.Permission):
		return DocumentACL{}, ErrInvalidACL
	case req.Effect != "ALLOW" && req.Effect != "DENY":
		return DocumentACL{}, ErrInvalidACL
	}
	doc, err := s.repo.GetDocument(ctx, *req.DocumentID)
	if err != nil {
		return DocumentACL{}, err
	}
	if doc.CompanyID != req.CompanyID {
		return DocumentACL{}, ErrDocumentNotFound
	}
	var added DocumentACL
	err = s.repo.InTx(ctx, func(tx *Repository) error {
		// One change of the entries of a document at a time: see ErrLastEntry.
		if _, err := tx.db.Exec(ctx, `SELECT 1 FROM documents WHERE id=$1 FOR UPDATE`, *req.DocumentID); err != nil {
			return err
		}
		var replaced []string
		if added, replaced, err = tx.InsertACL(ctx, req); err != nil {
			return err
		}
		return s.recordTx(ctx, tx.db.(pgx.Tx), req.GrantedBy, "documents.access_added", req.CompanyID, *req.DocumentID, map[string]any{"principal_type": req.PrincipalType, "principal_id": *req.PrincipalID, "permission": req.Permission, "effect": req.Effect, "expires_at": req.ExpiresAt, "replaced": replaced})
	})
	return added, err
}

// AddLink adds a cross-module reference.
func (s *Service) AddLink(ctx context.Context, req CreateLinkRequest) (DocumentLink, error) {
	return s.repo.InsertLink(ctx, req)
}

// RemoveLink removes a cross-module reference.
func (s *Service) RemoveLink(ctx context.Context, id int64) error {
	return s.repo.DeleteLink(ctx, id)
}

// ListLinks returns links for a document version.
func (s *Service) ListLinks(ctx context.Context, documentVersionID int64) ([]DocumentLink, error) {
	return s.repo.ListLinks(ctx, documentVersionID)
}

// DefaultReviewStepName names the single review step a submission creates.
const DefaultReviewStepName = "Review"

// SubmitForReview moves a DRAFT version of the company to UNDER_REVIEW and
// creates its one default PENDING review step (no assigned reviewer), in one
// transaction.
func (s *Service) SubmitForReview(ctx context.Context, companyID, versionID, actorID int64) (DocumentVersion, error) {
	if companyID <= 0 || versionID <= 0 || actorID <= 0 {
		return DocumentVersion{}, errors.New("documents: company, version and actor are required")
	}
	err := s.repo.InTx(ctx, func(tx *Repository) error {
		status, archived, err := tx.LockVersionStatus(ctx, versionID)
		if err != nil {
			return err
		}
		if archived && s.Controlled() {
			return ErrArchived
		}
		version, err := tx.GetDocumentVersion(ctx, versionID)
		if err != nil {
			return err
		}
		if version.CompanyID != companyID {
			return ErrDocumentVersionNotFound
		}
		if status != StatusDraft {
			return ErrReviewNotOpen
		}
		if err := tx.InsertReviewStep(ctx, DocumentReviewStep{
			CompanyID:         version.CompanyID,
			DocumentVersionID: versionID,
			StepOrder:         1,
			Name:              DefaultReviewStepName,
			RequiredApprovals: 1,
			Status:            "PENDING",
		}); err != nil {
			return err
		}
		_, err = tx.SetVersionStatus(ctx, versionID, StatusUnderReview, actorID)
		return err
	})
	if err != nil {
		return DocumentVersion{}, err
	}
	return s.repo.GetDocumentVersion(ctx, versionID)
}

// RecordReviewDecision records one reviewer's APPROVED or REJECTED decision
// on a PENDING step of an UNDER_REVIEW version of the company, then moves
// the version to APPROVED when every step is approved or to REJECTED on a
// rejection, in one transaction.
func (s *Service) RecordReviewDecision(ctx context.Context, req ReviewDecisionRequest) (DocumentReviewDecision, error) {
	req.Decision = strings.ToUpper(strings.TrimSpace(req.Decision))
	if req.Decision != "APPROVED" && req.Decision != "REJECTED" {
		return DocumentReviewDecision{}, ErrInvalidReviewDecision
	}
	if req.CompanyID <= 0 || req.DocumentVersionID <= 0 || req.StepID <= 0 || req.ReviewerID <= 0 {
		return DocumentReviewDecision{}, ErrInvalidReviewDecision
	}
	var decision DocumentReviewDecision
	err := s.repo.InTx(ctx, func(tx *Repository) error {
		status, archived, err := tx.LockVersionStatus(ctx, req.DocumentVersionID)
		if err != nil {
			return err
		}
		if archived && s.Controlled() {
			return ErrArchived
		}
		version, err := tx.GetDocumentVersion(ctx, req.DocumentVersionID)
		if err != nil {
			return err
		}
		if version.CompanyID != req.CompanyID {
			return ErrDocumentVersionNotFound
		}
		step, err := tx.GetReviewStep(ctx, req.StepID)
		if err != nil {
			return err
		}
		if step.DocumentVersionID != req.DocumentVersionID || step.CompanyID != req.CompanyID {
			return ErrInvalidReviewDecision
		}
		if step.ReviewerUserID != nil && *step.ReviewerUserID != req.ReviewerID {
			return ErrInvalidReviewDecision
		}
		if s.Controlled() && version.CreatedBy == req.ReviewerID && req.Decision == "APPROVED" {
			return ErrOwnVersion
		}
		// Insert before the state check so a repeat by the same reviewer
		// reports ErrReviewAlreadyDecided (UNIQUE(review_step_id,
		// reviewer_id)); any refusal below rolls the insert back.
		decision, err = tx.InsertReviewDecision(ctx, req)
		if err != nil {
			return err
		}
		if status != StatusUnderReview || step.Status != "PENDING" {
			return ErrReviewNotOpen
		}
		if err := tx.UpdateReviewStepStatus(ctx, req.StepID, req.Decision, req.ReviewerID); err != nil {
			return err
		}
		if req.Decision == "REJECTED" {
			_, err = tx.SetVersionStatus(ctx, req.DocumentVersionID, StatusRejected, req.ReviewerID)
			return err
		}
		allApproved, err := tx.AreAllReviewStepsApproved(ctx, req.DocumentVersionID)
		if err != nil {
			return err
		}
		if !allApproved {
			return nil
		}
		if _, err = tx.SetVersionStatus(ctx, req.DocumentVersionID, StatusApproved, req.ReviewerID); err != nil {
			return err
		}
		_, err = tx.db.Exec(ctx, `UPDATE document_versions SET approved_by=$2,approved_at=NOW() WHERE id=$1`, req.DocumentVersionID, req.ReviewerID)
		return err
	})
	if err != nil {
		return DocumentReviewDecision{}, err
	}
	return decision, nil
}

// Signatures

const (
	// DefaultSignatureMeaning is the challenge meaning when the request gives
	// none.
	DefaultSignatureMeaning = "Approved as effective version"
	// SignaturePolicyVersion is the signature policy recorded on challenges
	// and signatures.
	SignaturePolicyVersion = 1
	// SignatureAuthMethodSession is the auth_method of signatures for which no
	// credential was entered again.
	SignatureAuthMethodSession = "session"
)

// CreateSignatureChallenge issues a one-time challenge for a version of the
// company. An empty meaning becomes DefaultSignatureMeaning.
func (s *Service) CreateSignatureChallenge(ctx context.Context, companyID, versionID, signerID int64, meaning string, expiry time.Duration) (DocumentSignatureChallenge, error) {
	if companyID <= 0 || versionID <= 0 || signerID <= 0 || expiry <= 0 {
		return DocumentSignatureChallenge{}, errors.New("documents: company, version, signer and expiry are required")
	}
	version, err := s.repo.GetDocumentVersion(ctx, versionID)
	if err != nil {
		return DocumentSignatureChallenge{}, err
	}
	if version.CompanyID != companyID {
		return DocumentSignatureChallenge{}, ErrDocumentVersionNotFound
	}
	meaning = strings.TrimSpace(meaning)
	if meaning == "" {
		meaning = DefaultSignatureMeaning
	}

	challengeID, err := s.repo.InsertSignatureChallenge(ctx, SignatureChallengeRequest{
		CompanyID:         companyID,
		DocumentVersionID: versionID,
		SignerID:          signerID,
		Meaning:           meaning,
		PolicyVersion:     SignaturePolicyVersion,
		Expiry:            s.now().Add(expiry),
	})
	if err != nil {
		return DocumentSignatureChallenge{}, err
	}

	return s.repo.GetSignatureChallenge(ctx, challengeID)
}

// SignDocument signs a version with a challenge issued to the signer. The
// request's meaning (required) is what the signature records. The challenge
// is consumed atomically with the signature insert: a used, expired or
// foreign challenge returns ErrChallengeUnavailable and nothing is written.
func (s *Service) SignDocument(ctx context.Context, req SignDocumentRequest) (DocumentSignature, error) {
	req.Meaning = strings.TrimSpace(req.Meaning)
	if req.Meaning == "" {
		return DocumentSignature{}, ErrSignatureMeaningRequired
	}

	version, err := s.repo.GetDocumentVersion(ctx, req.DocumentVersionID)
	if err != nil {
		return DocumentSignature{}, err
	}
	if version.CompanyID != req.CompanyID {
		return DocumentSignature{}, ErrChallengeUnavailable
	}

	var recordHash string
	if version.BlobID != nil {
		blob, err := s.repo.GetBlob(ctx, *version.BlobID)
		if err == nil {
			recordHash = blob.ChecksumSha256
		}
	}

	// Without SignProven the signer has entered nothing again: the session and the
	// one-time challenge are all there is, and that is what is recorded.
	if req.authMethod == "" {
		req.authMethod = SignatureAuthMethodSession
	}
	return s.repo.SignWithChallenge(ctx, req, strconv.Itoa(version.VersionNumber), recordHash, SignaturePolicyVersion, req.authMethod, s.signable)
}

// ApplyRetention applies retention policies to a document version.
func (s *Service) ApplyRetention(ctx context.Context, versionID int64) error {
	if versionID <= 0 {
		return errors.New("documents: version id required")
	}
	version, err := s.repo.GetDocumentVersion(ctx, versionID)
	if err != nil {
		return err
	}
	policyID, retentionDays, err := s.repo.GetActiveRetentionPolicyForVersion(ctx, versionID)
	if err != nil {
		return fmt.Errorf("documents: no active retention policy for version: %w", err)
	}
	if retentionDays <= 0 {
		return errors.New("documents: retention policy has invalid duration")
	}

	triggerDate := s.now()
	expiryDate := triggerDate.AddDate(0, 0, retentionDays)

	return s.repo.InsertRetention(ctx, version.CompanyID, versionID, policyID, triggerDate, expiryDate)
}

// CreateLegalHold creates a legal hold.
func (s *Service) CreateLegalHold(ctx context.Context, req CreateLegalHoldRequest) (LegalHold, error) {
	return s.repo.InsertLegalHold(ctx, req)
}

// ReleaseLegalHold releases a legal hold.
func (s *Service) ReleaseLegalHold(ctx context.Context, holdID, releasedBy int64) error {
	return s.repo.ReleaseLegalHold(ctx, holdID, releasedBy)
}

// ExecuteApprovedDispositions processes approved disposition requests.
func (s *Service) ExecuteApprovedDispositions(ctx context.Context) error {
	dispositions, err := s.repo.GetPendingDispositions(ctx)
	if err != nil {
		return fmt.Errorf("documents: failed to get pending dispositions: %w", err)
	}

	var failures []error
	for _, req := range dispositions {
		if err := s.executeDisposition(ctx, req); err != nil {
			failures = append(failures, fmt.Errorf("disposition %d: %w", req.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Service) executeDisposition(ctx context.Context, req DispositionRequest) error {
	// 1. Get document version
	version, err := s.repo.GetDocumentVersion(ctx, req.DocumentVersionID)
	if err != nil {
		return s.failDisposition(ctx, req.ID, fmt.Sprintf("failed to get version: %v", err))
	}

	// 2. Check for active legal holds
	hasHold, err := s.repo.HasActiveLegalHoldForVersion(ctx, version.ID)
	if err != nil {
		return s.failDisposition(ctx, req.ID, fmt.Sprintf("failed to check legal hold: %v", err))
	}
	if hasHold {
		return s.failDisposition(ctx, req.ID, "blocked by active legal hold")
	}

	// 3. Delete from storage if it has a blob
	var evidence string
	if version.BlobID != nil {
		blob, err := s.repo.GetBlob(ctx, *version.BlobID)
		if err != nil {
			return s.failDisposition(ctx, req.ID, fmt.Sprintf("failed to load blob: %v", err))
		}
		if blob.StorageKey != "" {
			if s.storage == nil {
				return s.failDisposition(ctx, req.ID, "document storage is not configured")
			}
			shared, refErr := s.repo.HasOtherBlobReferences(ctx, blob.ID, version.ID)
			if refErr != nil {
				return s.failDisposition(ctx, req.ID, fmt.Sprintf("failed to check blob references: %v", refErr))
			}
			if shared {
				evidence = fmt.Sprintf("{\"blob_retained\": true, \"blob_id\": %d}", blob.ID)
			} else {
				err = s.storage.Delete(ctx, blob.StorageKey)
				if err != nil {
					return s.failDisposition(ctx, req.ID, fmt.Sprintf("storage delete failed: %v", err))
				}
				evidence = fmt.Sprintf("{\"deleted_blob_id\": %d, \"deleted_key\": \"%s\"}", blob.ID, blob.StorageKey)
			}
		} else {
			evidence = "{\"status\": \"no_blob_found\"}"
		}
	} else {
		evidence = "{\"status\": \"no_blob_attached\"}"
	}

	// 4. Set document version to ARCHIVED/DELETED
	actorID := req.RequestedBy
	if actorID <= 0 {
		actorID = 1
	}
	_, err = s.repo.SetVersionStatus(ctx, req.DocumentVersionID, StatusArchived, actorID)
	if err != nil {
		return s.failDisposition(ctx, req.ID, fmt.Sprintf("failed to update version status: %v", err))
	}

	// 5. Update request to EXECUTED
	now := s.now()

	err = s.repo.UpdateDispositionExecution(ctx, DispositionExecutionUpdate{
		ID:                req.ID,
		Status:            "EXECUTED",
		ExecutedAt:        &now,
		ExecutedBy:        &actorID,
		ExecutionEvidence: []byte(evidence),
	})

	return err
}

func (s *Service) failDisposition(ctx context.Context, id int64, errMsg string) error {
	return s.repo.UpdateDispositionExecution(ctx, DispositionExecutionUpdate{
		ID:           id,
		Status:       "FAILED",
		ErrorMessage: &errMsg,
	})
}

// ListClassifications returns all active classifications.
func (s *Service) ListClassifications(ctx context.Context, companyID int64) ([]DocumentClassification, error) {
	return s.repo.ListClassifications(ctx, companyID)
}

// GetClassification returns a classification by ID.
func (s *Service) GetClassification(ctx context.Context, id int64) (DocumentClassification, error) {
	return s.repo.GetClassification(ctx, id)
}

// ListCategories returns categories for a company.
func (s *Service) ListCategories(ctx context.Context, companyID int64) ([]DocumentCategory, error) {
	return s.repo.ListCategories(ctx, companyID)
}

// GetCategory returns a category by ID.
func (s *Service) GetCategory(ctx context.Context, id int64) (DocumentCategory, error) {
	return s.repo.GetCategory(ctx, id)
}

// CreateCategoryRequest defines the payload for creating a category.
type CreateCategoryRequest struct {
	CompanyID   int64
	ParentID    *int64
	Code        string
	Name        string
	Description string
	Active      bool
	ActorID     int64
}

// CreateCategory creates a new document category.
func (s *Service) CreateCategory(ctx context.Context, req CreateCategoryRequest) (DocumentCategory, error) {
	return s.repo.InsertCategory(ctx, req)
}

// ListNumberingRules returns numbering rules for a company.
func (s *Service) ListNumberingRules(ctx context.Context, companyID int64) ([]DocumentNumberingRule, error) {
	return s.repo.ListNumberingRules(ctx, companyID)
}

// UpdateDocumentRequest defines the payload for updating a document.
type UpdateDocumentRequest struct {
	Title            string
	Description      string
	CategoryID       *int64
	ClassificationID *int64
	OwnerID          *int64
	ActorID          int64
}

// Validate ensures the update request can be processed.
func (r UpdateDocumentRequest) Validate() error {
	if r.ActorID <= 0 {
		return errors.New("documents: actor id required")
	}
	return nil
}

// CreateACLRequest defines the payload for creating an ACL.
type CreateACLRequest struct {
	CompanyID        int64
	DocumentID       *int64
	ClassificationID *int64
	PrincipalType    string
	PrincipalID      *int64
	Permission       string
	Effect           string
	GrantedBy        int64
	ExpiresAt        *time.Time
}

// CreateLinkRequest defines the payload for creating a document link.
type CreateLinkRequest struct {
	CompanyID         int64
	DocumentVersionID int64
	TargetModule      string
	TargetID          int64
	TargetCompanyID   int64
	LinkType          string
	Description       string
	CreatedBy         int64
}

// ReviewDecisionRequest defines the payload for a review decision.
type ReviewDecisionRequest struct {
	CompanyID         int64
	DocumentVersionID int64
	StepID            int64
	ReviewerID        int64
	Decision          string
	Comments          string
}

// CreateLegalHoldRequest defines the payload for creating a legal hold.
type CreateLegalHoldRequest struct {
	CompanyID   int64
	Name        string
	Description string
	ScopeType   string
	ScopeID     *int64
	InitiatedBy int64
}

// CreateDispositionRequest defines the payload for creating a disposition request.
type CreateDispositionRequest struct {
	CompanyID         int64
	DocumentVersionID int64
	PolicyID          int64
	RequestedBy       int64
	Reason            string
}

// validateStatusTransition validates if a status transition is allowed.
func validateStatusTransition(newStatus Status) error {
	validStatuses := []Status{StatusDraft, StatusSubmitted, StatusUnderReview, StatusApproved, StatusRejected, StatusPublished, StatusArchived}
	for _, s := range validStatuses {
		if s == newStatus {
			return nil
		}
	}
	return fmt.Errorf("documents: invalid status %s", newStatus)
}
