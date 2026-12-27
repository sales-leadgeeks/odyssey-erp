package documents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrReviewClosed   = errors.New("documents: review or its version is in another state")
	ErrVoted          = errors.New("documents: reviewer has decided")
	ErrNoReview       = errors.New("documents: step does not exist, or not for this version")
	ErrNoDecision     = errors.New("documents: decision is missing")
	ErrNotNewest      = errors.New("documents: a newer version is the one to review")
	ErrReviewPlan     = errors.New("documents: more approvals than reviewers, or too many reviewers")
	ErrReviewer       = errors.New("documents: somebody who was chosen may not review this version")
	ErrReviewerTwice  = errors.New("documents: somebody reviews this version already")
	ErrReviewDue      = errors.New("documents: the review would be due in the past")
	ErrChangesMissing = errors.New("documents: whoever asks for changes says why")
	ErrNotReviewer    = errors.New("documents: the review belongs to somebody else")
	ErrOwnReviewers   = errors.New("documents: the author does not replace the reviewers of their version")
	ErrNotYourTurn    = errors.New("documents: others review before")
	ErrTextTooLong    = errors.New("documents: the text is too long")
)

func init() {
	for err, message := range map[error]string{
		ErrReviewClosed:   "Tinjauan ini tidak terbuka untuk tindakan itu / This review is not open for that",
		ErrVoted:          "Anda sudah memutuskan / You have decided already",
		ErrNoReview:       "Tinjauan tidak ditemukan / Review not found",
		ErrNoDecision:     "Pilih keputusan / Choose a decision",
		ErrNotNewest:      "Ada versi yang lebih baru, dan versi itulah yang ditinjau / There is a newer version, and that is the one to review",
		ErrReviewPlan:     "Paling banyak 20 peninjau, dan persetujuan yang diperlukan tidak lebih banyak daripada peninjaunya / At most 20 reviewers, and no more approvals than reviewers",
		ErrReviewer:       "Orang yang dipilih tidak dapat meninjau versi ini / Somebody who was chosen cannot review this version",
		ErrReviewerTwice:  "Orang ini sudah meninjau versi ini / This person reviews this version already",
		ErrReviewDue:      "Batas waktu tinjauan sudah lewat / The review would be due in the past",
		ErrChangesMissing: "Tuliskan apa yang perlu diubah / Say what has to change",
		ErrNotReviewer:    "Tinjauan ini milik orang lain / This review belongs to somebody else",
		ErrOwnReviewers:   "Pembuat versi tidak mengganti peninjaunya; minta administrator dokumen yang lain / The author of a version does not replace its reviewers; ask another administrator of documents",
		ErrNotYourTurn:    "Belum giliran Anda; orang lain meninjau dahulu / It is not your turn yet; somebody else reviews first",
		ErrTextTooLong:    "Tulisan ini terlalu panjang; paling banyak 2.000 huruf / This text is too long; at most 2,000 letters",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

const (
	mostReviewers = 20
	mostLetters   = 2000 // of a reason or a comment
)

// ReviewPlan says who reviews a version, and how.
type ReviewPlan struct {
	Reviewers []int64 // in the order of their turns. Without any, whoever may review it does, and one approval is enough.
	InTurn    bool
	Needed    int       // approvals; zero for those of everybody
	Due       time.Time // the last day, zero for none
}

// mayReview are the people who may review version $1 of company $2: everybody that the route of a decision would let
// in, except its author.
const mayReview = `SELECT u.id,COALESCE(NULLIF(u.name,''),u.email) AS name FROM document_versions v JOIN users u ON u.is_active AND u.id<>v.created_by
	JOIN LATERAL (SELECT ARRAY_AGG(LOWER(p.name)) AS names FROM rbac_user_role_assignments a JOIN role_permissions g ON g.role_id=a.role_id JOIN permissions p ON p.id=g.permission_id
		WHERE a.company_id=v.company_id AND a.user_id=u.id AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) AND p.name LIKE 'documents.%') rights ON TRUE
	WHERE v.id=$1 AND v.company_id=$2 AND 'documents.view'=ANY(rights.names) AND rights.names && ARRAY['documents.review','documents.approve']
		AND ('documents.admin'=ANY(rights.names) OR document_may(v.document_id,u.id,'APPROVE',TRUE))`

// Person is somebody who can be chosen.
type Person struct {
	ID   int64
	Name string
}

// Reviewers are the people who may review a version.
func (s *Service) Reviewers(ctx context.Context, companyID, versionID int64) ([]Person, error) {
	rows, err := s.repo.pool.Query(ctx, mayReview+` ORDER BY 2,1`, versionID, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Person])
}

// chosen refuses people who may not review the version.
func chosen(ctx context.Context, tx pgx.Tx, companyID, versionID int64, people []int64) error {
	var may int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM (`+mayReview+`) may WHERE id=ANY($3)`, versionID, companyID, people).Scan(&may); err != nil {
		return err
	}
	if may != len(people) {
		return ErrReviewer
	}
	return nil
}

// AskForReview submits a draft to the people of the plan.
func (s *Service) AskForReview(ctx context.Context, companyID, versionID, actorID int64, plan ReviewPlan) error {
	people := len(plan.Reviewers)
	if plan.Needed == 0 {
		plan.Needed = max(people, 1)
	}
	if plan.Needed < 0 || plan.Needed > max(people, 1) || people > mostReviewers {
		return ErrReviewPlan
	}
	if sorted := slices.Sorted(slices.Values(plan.Reviewers)); len(slices.Compact(sorted)) != people {
		return ErrReviewerTwice
	}
	var due *time.Time
	if !plan.Due.IsZero() {
		if plan.Due.Before(shared.BusinessDate(s.now())) {
			return ErrReviewDue
		}
		due = &plan.Due
	}
	return s.repo.InTx(ctx, func(repo *Repository) error {
		tx := repo.db.(pgx.Tx)
		status, archived, err := repo.LockVersionStatus(ctx, companyID, versionID)
		switch {
		case err != nil:
			return err
		case archived:
			return ErrArchived
		case status != StatusDraft:
			return ErrReviewClosed
		}
		var documentID int64
		var newer bool
		if err := tx.QueryRow(ctx, `SELECT v.document_id,EXISTS (SELECT 1 FROM document_versions n WHERE n.document_id=v.document_id AND n.version_number>v.version_number) FROM document_versions v WHERE v.id=$1 AND v.company_id=$2`, versionID, companyID).Scan(&documentID, &newer); err != nil {
			return err
		}
		if newer {
			return ErrNotNewest
		}
		if err := chosen(ctx, tx, companyID, versionID, plan.Reviewers); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO document_reviews(document_version_id,company_id,in_turn,approvals_needed,due_on,asked_by) VALUES($1,$2,$3,$4,$5,$6)`, versionID, companyID, plan.InTurn, plan.Needed, due, actorID); err != nil {
			return err
		}
		// The day ends in the time zone of the business.
		const dueAt = `(($4::date+1)::timestamp AT TIME ZONE 'Asia/Jakarta')-INTERVAL '1 second'`
		if people == 0 {
			_, err = tx.Exec(ctx, `INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,due_at) VALUES($1,$2,1,$3,`+dueAt+`)`, companyID, versionID, DefaultReviewStepName, due)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,due_at,reviewer_user_id,turn,status)
				SELECT $1,$2,n,$3,`+dueAt+`,person,CASE WHEN $6 THEN n ELSE 1 END,CASE WHEN $6 AND n>1 THEN 'WAITING' ELSE 'PENDING' END FROM UNNEST($5::bigint[]) WITH ORDINALITY r(person,n)`,
				companyID, versionID, DefaultReviewStepName, due, plan.Reviewers, plan.InTurn)
		}
		if err != nil {
			return err
		}
		if _, err := repo.SetVersionStatus(ctx, companyID, versionID, StatusUnderReview, actorID); err != nil {
			return err
		}
		return s.recordTx(ctx, tx, actorID, "documents.review_asked", companyID, documentID, map[string]any{"version_id": versionID, "reviewers": plan.Reviewers, "in_turn": plan.InTurn, "needed": plan.Needed, "due_on": due})
	})
}

// reviewStep is a step while somebody acts on it.
type reviewStep struct {
	documentID, author int64
	status             string
	reviewer           *int64
	needed             int
	open               bool // the version is under review
	decided            bool // by the one who acts now
}

// openStep locks the version of a step for the transaction and returns the step.
func openStep(ctx context.Context, repo *Repository, companyID, versionID, stepID, actorID int64) (step reviewStep, err error) {
	status, archived, err := repo.LockVersionStatus(ctx, companyID, versionID)
	if err != nil {
		return step, err
	}
	if archived {
		return step, ErrArchived
	}
	step.open = status == StatusUnderReview
	// All steps of a review from an earlier release have to approve.
	err = repo.db.QueryRow(ctx, `SELECT v.document_id,v.created_by,s.status,s.reviewer_user_id,COALESCE(r.approvals_needed,(SELECT COUNT(*) FROM document_review_steps o WHERE o.document_version_id=v.id AND o.status<>'PASSED_ON')),
			EXISTS (SELECT 1 FROM document_review_decisions q WHERE q.review_step_id=s.id AND q.reviewer_id=$4)
		FROM document_review_steps s JOIN document_versions v ON v.id=s.document_version_id LEFT JOIN document_reviews r ON r.document_version_id=v.id
		WHERE s.id=$1 AND s.document_version_id=$2 AND s.company_id=$3`, stepID, versionID, companyID, actorID).Scan(&step.documentID, &step.author, &step.status, &step.reviewer, &step.needed, &step.decided)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNoReview
	}
	return step, err
}

// decideReview records what a reviewer decided. Whoever asks for changes ends the review for everybody: the file has to
// change anyway. Enough approvals end it too.
func (s *Service) decideReview(ctx context.Context, req ReviewDecisionRequest) (decision DocumentReviewDecision, err error) {
	switch {
	case req.Decision != "APPROVED" && req.Decision != "REJECTED":
		return decision, ErrNoDecision
	case req.Decision == "REJECTED" && req.Comments == "":
		return decision, ErrChangesMissing
	case utf8.RuneCountInString(req.Comments) > mostLetters:
		return decision, ErrTextTooLong
	}
	err = s.repo.InTx(ctx, func(repo *Repository) error {
		step, err := openStep(ctx, repo, req.CompanyID, req.DocumentVersionID, req.StepID, req.ReviewerID)
		switch {
		case err != nil:
			return err
		case step.author == req.ReviewerID:
			return ErrOwnVersion
		case step.reviewer != nil && *step.reviewer != req.ReviewerID:
			return ErrNotReviewer
		case step.decided:
			return ErrVoted
		case step.open && step.status == "WAITING":
			return ErrNotYourTurn
		case !step.open || step.status != "PENDING":
			return ErrReviewClosed
		}
		if decision, err = repo.InsertReviewDecision(ctx, req); err != nil {
			return err
		}
		if err = repo.UpdateReviewStepStatus(ctx, req.CompanyID, req.StepID, req.Decision, req.ReviewerID); err != nil {
			return err
		}
		outcome := StatusRejected
		if req.Decision == "APPROVED" {
			outcome = StatusApproved
			var approved int
			if err = repo.db.QueryRow(ctx, `SELECT COUNT(*) FROM document_review_steps WHERE document_version_id=$1 AND company_id=$2 AND status='APPROVED'`, req.DocumentVersionID, req.CompanyID).Scan(&approved); err != nil {
				return err
			}
			if approved < step.needed {
				return nextTurn(ctx, repo, req.CompanyID, req.DocumentVersionID)
			}
		}
		if err = skipTheRest(ctx, repo, req.CompanyID, req.DocumentVersionID); err != nil {
			return err
		}
		if _, err = repo.SetVersionStatus(ctx, req.CompanyID, req.DocumentVersionID, outcome, req.ReviewerID); err != nil || outcome == StatusRejected {
			return err
		}
		_, err = repo.db.Exec(ctx, `UPDATE document_versions SET approved_by=$2,approved_at=NOW() WHERE id=$1 AND company_id=$3`, req.DocumentVersionID, req.ReviewerID, req.CompanyID)
		return err
	})
	if err != nil {
		return DocumentReviewDecision{}, err
	}
	return decision, nil
}

// nextTurn asks those who come next, once nobody is left whose turn it is.
func nextTurn(ctx context.Context, repo *Repository, companyID, versionID int64) error {
	_, err := repo.db.Exec(ctx, `UPDATE document_review_steps s SET status='PENDING' WHERE s.document_version_id=$1 AND s.company_id=$2 AND s.status='WAITING'
		AND s.turn=(SELECT MIN(w.turn) FROM document_review_steps w WHERE w.document_version_id=$1 AND w.company_id=$2 AND w.status='WAITING')
		AND NOT EXISTS (SELECT 1 FROM document_review_steps p WHERE p.document_version_id=$1 AND p.company_id=$2 AND p.status='PENDING')`, versionID, companyID)
	return err
}

func skipTheRest(ctx context.Context, repo *Repository, companyID, versionID int64) error {
	_, err := repo.db.Exec(ctx, `UPDATE document_review_steps SET status='SKIPPED' WHERE document_version_id=$1 AND company_id=$2 AND status IN ('PENDING','WAITING')`, versionID, companyID)
	return err
}

// PassOn gives the place of a reviewer to somebody else. They do it themselves, or whoever administers documents does,
// for somebody who is away.
func (s *Service) PassOn(ctx context.Context, viewer Viewer, versionID, stepID, to int64, why string) error {
	if why = strings.TrimSpace(why); utf8.RuneCountInString(why) > mostLetters {
		return ErrTextTooLong
	}
	return s.repo.InTx(ctx, func(repo *Repository) error {
		step, err := openStep(ctx, repo, viewer.CompanyID, versionID, stepID, viewer.UserID)
		switch {
		case err != nil:
			return err
		case !step.open, step.status != "PENDING" && step.status != "WAITING", step.reviewer == nil:
			return ErrReviewClosed
		case *step.reviewer != viewer.UserID && !viewer.Admin:
			return ErrNotReviewer
		case step.author == viewer.UserID: // who wrote it does not say who reviews it in the place of somebody else
			return ErrOwnReviewers
		}
		tx := repo.db.(pgx.Tx)
		if err := chosen(ctx, tx, viewer.CompanyID, versionID, []int64{to}); err != nil {
			return err
		}
		if err := repo.UpdateReviewStepStatus(ctx, viewer.CompanyID, stepID, "PASSED_ON", viewer.UserID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO document_review_steps(company_id,document_version_id,step_order,name,due_at,reviewer_user_id,turn,status,passed_from,passed_by,passed_why)
			SELECT company_id,document_version_id,(SELECT MAX(step_order)+1 FROM document_review_steps o WHERE o.document_version_id=s.document_version_id),name,due_at,$3,turn,$4,id,$5,NULLIF($6,'')
			FROM document_review_steps s WHERE id=$1 AND company_id=$2`, stepID, viewer.CompanyID, to, step.status, viewer.UserID, why)
		if isUniqueViolation(err) {
			return ErrReviewerTwice
		}
		if err != nil {
			return err
		}
		return s.recordTx(ctx, tx, viewer.UserID, "documents.review_passed_on", viewer.CompanyID, step.documentID, map[string]any{"version_id": versionID, "from": *step.reviewer, "to": to})
	})
}

// overtake ends the open review of the versions before a new one. They are drafts again: nobody has decided about them.
func (s *Service) overtake(ctx context.Context, repo *Repository, version DocumentVersion, actorID int64) error {
	rows, err := repo.db.Query(ctx, `UPDATE document_versions SET status='DRAFT' WHERE document_id=$1 AND company_id=$2 AND id<>$3 AND status='UNDER_REVIEW' RETURNING id`, version.DocumentID, version.CompanyID, version.ID)
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ended {
		if err := skipTheRest(ctx, repo, version.CompanyID, id); err != nil {
			return err
		}
		if _, err := repo.db.Exec(ctx, `UPDATE document_reviews SET overtaken_by=$3 WHERE document_version_id=$1 AND company_id=$2`, id, version.CompanyID, version.ID); err != nil {
			return err
		}
		if err := s.recordTx(ctx, repo.db.(pgx.Tx), actorID, "documents.review_ended", version.CompanyID, version.DocumentID, map[string]any{"version_id": id, "by_version_id": version.ID}); err != nil {
			return err
		}
	}
	return nil
}

// Review is the review of a version as its page shows it.
type Review struct {
	Asked     bool // false for a draft that nobody has submitted
	InTurn    bool
	Needed    int
	Approved  int
	Due       *time.Time
	AskedBy   string
	AskedAt   *time.Time
	Overtaken int // the number of the version that ended it
	Newest    bool
	Late      bool
	Steps     []ReviewStep
	Mine      int64 // the step that the viewer decides now
}

// ReviewStep is the place of a reviewer.
type ReviewStep struct {
	ID          int64
	Turn        int    // zero where nobody was named
	Reviewer    string // empty where nobody was named and nobody has decided
	Status      string
	Reason      string
	DecidedAt   *time.Time
	PassedOnBy  string // to this reviewer
	PassedOnWhy string
	MayPassOn   bool // by the viewer
	Away        bool // the reviewer may no longer review it: they have left, or lost the permission or the access
	reviewerID  *int64
	decidedBy   *int64
}

// ReviewOf returns the review of a version.
func (s *Service) ReviewOf(ctx context.Context, viewer Viewer, version DocumentVersion) (review Review, err error) {
	var older bool
	err = s.repo.pool.QueryRow(ctx, `SELECT r.document_version_id IS NOT NULL,COALESCE(r.in_turn,FALSE),COALESCE(r.approvals_needed,(SELECT COUNT(*) FROM document_review_steps s WHERE s.document_version_id=v.id AND s.status<>'PASSED_ON')),r.due_on,COALESCE(NULLIF(u.name,''),u.email,''),r.asked_at,
			COALESCE((SELECT o.version_number FROM document_versions o WHERE o.id=r.overtaken_by),0),EXISTS (SELECT 1 FROM document_versions n WHERE n.document_id=v.document_id AND n.version_number>v.version_number)
		FROM document_versions v LEFT JOIN document_reviews r ON r.document_version_id=v.id LEFT JOIN users u ON u.id=r.asked_by WHERE v.id=$1 AND v.company_id=$2`, version.ID, viewer.CompanyID).
		Scan(&review.Asked, &review.InTurn, &review.Needed, &review.Due, &review.AskedBy, &review.AskedAt, &review.Overtaken, &older)
	if err != nil {
		return review, err
	}
	review.Newest = !older
	rows, err := s.repo.pool.Query(ctx, `SELECT s.id,COALESCE(s.turn,0),COALESCE(NULLIF(u.name,''),u.email,''),s.status,COALESCE(q.comment,''),q.decided_at,COALESCE(NULLIF(p.name,''),p.email,''),COALESCE(s.passed_why,''),s.reviewer_user_id,q.reviewer_id
		FROM document_review_steps s LEFT JOIN document_review_decisions q ON q.review_step_id=s.id LEFT JOIN users u ON u.id=COALESCE(s.reviewer_user_id,q.reviewer_id) LEFT JOIN users p ON p.id=s.passed_by
		WHERE s.document_version_id=$1 AND s.company_id=$2 ORDER BY s.turn,s.step_order,q.id`, version.ID, viewer.CompanyID)
	if err != nil {
		return review, err
	}
	review.Steps, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (step ReviewStep, err error) {
		err = row.Scan(&step.ID, &step.Turn, &step.Reviewer, &step.Status, &step.Reason, &step.DecidedAt, &step.PassedOnBy, &step.PassedOnWhy, &step.reviewerID, &step.decidedBy)
		return step, err
	})
	if err != nil {
		return review, err
	}
	open := version.Status == StatusUnderReview
	able, err := s.able(ctx, viewer.CompanyID, version.ID, review.Steps, open)
	if err != nil {
		return review, err
	}
	review.Asked = review.Asked || len(review.Steps) > 0
	review.Late = open && review.Due != nil && review.Due.Before(shared.BusinessDate(s.now()))
	for i := range review.Steps {
		step := &review.Steps[i]
		if step.Status == "APPROVED" {
			review.Approved++
		}
		waits := open && (step.Status == "PENDING" || step.Status == "WAITING")
		step.Away = waits && step.reviewerID != nil && !slices.Contains(able, *step.reviewerID)
		mine := step.reviewerID != nil && *step.reviewerID == viewer.UserID
		step.MayPassOn = waits && step.reviewerID != nil && (mine || viewer.Admin) && version.CreatedBy != viewer.UserID
		if open && review.Mine == 0 && step.Status == "PENDING" && (mine || step.reviewerID == nil) && version.CreatedBy != viewer.UserID {
			review.Mine = step.ID
		}
	}
	return review, nil
}

// able are those of the reviewers who may still review a version: a right can end between the question and the answer.
func (s *Service) able(ctx context.Context, companyID, versionID int64, steps []ReviewStep, open bool) ([]int64, error) {
	var asked []int64
	for _, step := range steps {
		if open && step.reviewerID != nil {
			asked = append(asked, *step.reviewerID)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	rows, err := s.repo.pool.Query(ctx, `SELECT id FROM (`+mayReview+` AND u.id=ANY($3)) may`, versionID, companyID, asked)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
