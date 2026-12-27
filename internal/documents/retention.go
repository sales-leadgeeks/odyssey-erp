package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/storage"
)

// A policy says how long versions are kept after something happened to them. When that time is over the program
// proposes to dispose of them, and a person decides. What a legal hold covers is not disposed of.

var (
	ErrPolicyNew     = errors.New("documents: retention policy exists or is not valid")
	ErrHoldNew       = errors.New("documents: legal hold exists or is not valid")
	ErrHoldOver      = errors.New("documents: legal hold is not active")
	ErrHeld          = errors.New("documents: version is under a legal hold")
	ErrInForce       = errors.New("documents: version is in force or under review")
	ErrDisposed      = errors.New("documents: version was disposed of")
	ErrProposed      = errors.New("documents: disposal is proposed already")
	ErrDecided       = errors.New("documents: disposal was decided already")
	ErrOwnProposal   = errors.New("documents: whoever proposes a disposal does not decide it")
	ErrReasonMissing = errors.New("documents: reason is required")
	ErrKeepUntil     = errors.New("documents: day until which a version is kept is required")
	ErrNoPolicy      = errors.New("documents: no retention policy applies yet")
	ErrKept          = errors.New("documents: version is still kept")
	ErrNothingChosen = errors.New("documents: no proposal is chosen")
	ErrNotApproved   = errors.New("documents: disposal is not approved, or done already")
)

func init() {
	for err, message := range map[error]string{
		ErrPolicyNew:     "Kode sudah dipakai, atau isiannya tidak valid; masa simpan 1 sampai 36500 hari / The code is in use, or something is not valid; documents are kept for 1 to 36500 days",
		ErrHoldNew:       "Nama sudah dipakai, atau dokumennya tidak ditemukan / The name is in use, or the document was not found",
		ErrHoldOver:      "Penahanan ini sudah dilepas / This hold has been released already",
		ErrHeld:          "Ditahan untuk kepentingan hukum; tidak dapat dimusnahkan / Under a legal hold; it cannot be disposed of",
		ErrInForce:       "Versi yang berlaku atau sedang ditinjau tidak dimusnahkan; arsipkan dokumennya dahulu / A version in force or under review is not disposed of; archive the document first",
		ErrDisposed:      "Versi ini sudah dimusnahkan / This version has been disposed of",
		ErrProposed:      "Pemusnahannya sudah diusulkan / Its disposal has been proposed already",
		ErrDecided:       "Usulan ini sudah diputuskan / This proposal has been decided already",
		ErrOwnProposal:   "Orang lain yang memutuskan usulan Anda / Somebody else decides your proposal",
		ErrReasonMissing: "Tulis alasannya / Enter the reason",
		ErrKeepUntil:     "Isi sampai kapan disimpan, setelah hari ini / Enter until when it is kept, a day after today",
		ErrNoPolicy:      "Belum ada kebijakan retensi yang berlaku untuk versi ini, atau kejadiannya belum ada / No retention policy applies to this version yet, or what it counts from has not happened",
		ErrKept:          "Versi ini masih harus disimpan menurut kebijakan atau keputusan; centang pengecualiannya bila memang harus lebih awal / This version is still to be kept, by a policy or a decision; tick the exception if it has to go earlier",
		ErrNothingChosen: "Pilih paling sedikit satu usulan / Choose at least one proposal",
		ErrNotApproved:   "Usulan ini tidak sedang disetujui, atau sudah dilaksanakan / This proposal is not approved, or was carried out already",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// What a policy counts from. Existing policies may name others, which nothing counts by itself.
const (
	FromCreation     = "CREATION"
	FromApproval     = "APPROVAL"
	FromPublication  = "PUBLICATION"
	FromSupersession = "SUPERSESSION" // or the day the document was archived
)

// Triggers lists them for a form.
var Triggers = []string{FromSupersession, FromCreation, FromApproval, FromPublication}

const (
	since = `CASE p.trigger_event WHEN 'CREATION' THEN v.created_at WHEN 'APPROVAL' THEN v.approved_at WHEN 'PUBLICATION' THEN v.effective_at
		WHEN 'SUPERSESSION' THEN COALESCE(v.superseded_at,CASE WHEN d.status='ARCHIVED' THEN d.effective_to END) END`
	// policyOf picks one policy for each version of company $1, or for $2: of those that name most, and of categories the nearest, the one that
	// keeps it longest. One whose time has not begun keeps it longer than any other.
	policyOf = `paths AS MATERIALIZED (SELECT id,document_category_path(id) AS path FROM document_categories WHERE company_id=$1),
		applies AS (SELECT v.id,v.company_id,p.id AS policy_id,` + since + ` AS since,p.retention_period_days AS days,(p.classification_ids IS NOT NULL)::int+(p.category_ids IS NOT NULL)::int AS names,
			(SELECT MIN(ARRAY_POSITION(c.path,x)) FROM UNNEST(p.category_ids) x) AS away
		FROM document_versions v JOIN documents d ON d.id=v.document_id LEFT JOIN paths c ON c.id=d.category_id JOIN retention_policies p ON p.company_id=v.company_id AND p.active
			AND (p.classification_ids IS NULL OR v.classification_id=ANY(p.classification_ids)) AND (p.category_ids IS NULL OR c.path && p.category_ids)
		WHERE v.disposed_at IS NULL AND v.company_id=$1 AND ($2=0 OR v.id=$2)),
		policy_of AS (SELECT DISTINCT ON (id) id,company_id,policy_id,since,days FROM (SELECT *,MIN(away) OVER (PARTITION BY id,names) AS nearest FROM applies) a
		WHERE away IS NULL OR away=nearest ORDER BY id,names DESC,since+days*INTERVAL '1 day' DESC NULLS FIRST,policy_id)`
	// inForce says that version v of document d is used, or on its way there. An approved one that a newer version
	// has overtaken is neither.
	inForce = `(d.status<>'ARCHIVED' AND (v.status IN ('UNDER_REVIEW','PUBLISHED','EFFECTIVE') OR v.status='APPROVED' AND NOT EXISTS (SELECT 1 FROM document_versions n WHERE n.document_id=v.document_id AND n.version_number>v.version_number AND n.status IN ('PUBLISHED','EFFECTIVE'))))`
	// keptUntil is the day until which version v is kept, by a policy or by a decision.
	keptUntil = `GREATEST((SELECT MAX(r.expiry_date) FROM document_retention r WHERE r.document_version_id=v.id),v.kept_until::timestamptz)`
	// waitsFor is the policy that keeps version v without an end, until what it counts from happens.
	waitsFor = `COALESCE((SELECT p.name FROM document_retention r JOIN retention_policies p ON p.id=r.policy_id WHERE r.document_version_id=v.id AND r.expiry_date IS NULL ORDER BY p.id LIMIT 1),'')`
)

// KeepRetention lets the worker propose what is due in the name of system. automatic says that it works out the
// dates from the policies as well; the profile v0.10-core has no page for them, and starts each by hand.
func (s *Service) KeepRetention(system int64, automatic bool) *Service {
	s.system, s.automatic = system, automatic
	return s
}

// schedule works out until when the versions of a company are kept, or a single one.
func (s *Service) schedule(ctx context.Context, tx pgx.Tx, companyID, versionID int64) error {
	// In one statement, so that all of it sees the table as it was. What another policy covers now, or none, is not
	// kept by the one before any more.
	added, err := tx.Exec(ctx, `WITH `+policyOf+`, gone AS (DELETE FROM document_retention r USING document_versions v WHERE v.id=r.document_version_id AND v.disposed_at IS NULL AND r.automatic
			AND r.company_id=$1 AND ($2=0 OR r.document_version_id=$2) AND NOT EXISTS (SELECT 1 FROM policy_of p WHERE p.id=r.document_version_id AND p.policy_id=r.policy_id))
		INSERT INTO document_retention(company_id,document_version_id,policy_id,trigger_date,expiry_date,automatic)
		SELECT company_id,id,policy_id,since,since+days*INTERVAL '1 day',TRUE FROM policy_of WHERE TRUE
		ON CONFLICT (document_version_id,policy_id) DO UPDATE SET trigger_date=EXCLUDED.trigger_date,expiry_date=EXCLUDED.expiry_date,status='ACTIVE',calculated_at=NOW()
		WHERE document_retention.automatic AND (document_retention.trigger_date,document_retention.expiry_date) IS DISTINCT FROM (EXCLUDED.trigger_date,EXCLUDED.expiry_date)`, companyID, versionID)
	if err != nil {
		return err
	}
	if added.RowsAffected() > 10000 { // or the database plans what follows for the few rows that it knows of
		if _, err := tx.Exec(ctx, `ANALYZE document_retention`); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE disposition_requests q SET status='WITHDRAWN',decided_at=NOW(),decision_note='Kebijakannya berubah / The policy has changed'
		WHERE q.status='PENDING' AND q.policy_id IS NOT NULL AND q.company_id=$1 AND ($2=0 OR q.document_version_id=$2)
			AND NOT EXISTS (SELECT 1 FROM document_retention r WHERE r.document_version_id=q.document_version_id AND r.policy_id=q.policy_id AND r.status='EXPIRED')`, companyID, versionID)
	return err
}

// ApplyRetention starts the time for which a version is kept. Where the program does that by itself it says until
// when, if a policy applies.
func (s *Service) ApplyRetention(ctx context.Context, companyID, versionID int64) error {
	if companyID <= 0 || versionID <= 0 {
		return errors.New("documents: version id required")
	}
	if !s.Controlled() {
		tag, err := s.repo.pool.Exec(ctx, `WITH `+policyOf+` INSERT INTO document_retention(company_id,document_version_id,policy_id,trigger_date,expiry_date)
			SELECT company_id,id,policy_id,NOW(),NOW()+days*INTERVAL '1 day' FROM policy_of WHERE days>0
			ON CONFLICT (document_version_id,policy_id) DO UPDATE SET trigger_date=EXCLUDED.trigger_date,expiry_date=EXCLUDED.expiry_date,status='ACTIVE',calculated_at=NOW()`, companyID, versionID)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNoPolicy
		}
		return err
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := s.schedule(ctx, tx, companyID, versionID); err != nil {
			return err
		}
		var kept bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM document_retention WHERE document_version_id=$1 AND company_id=$2 AND expiry_date IS NOT NULL)`, versionID, companyID).Scan(&kept); err != nil {
			return err
		}
		if !kept {
			return ErrNoPolicy
		}
		return nil
	})
}

// propose asks for a decision about every version whose time is over and that nothing keeps.
func (s *Service) propose(ctx context.Context, tx pgx.Tx) error {
	if s.system <= 0 {
		return errors.New("documents: no system user for proposals")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO disposition_requests(company_id,document_version_id,requested_by,reason,policy_id)
		SELECT DISTINCT ON (v.id) r.company_id,v.id,$1::bigint,FORMAT('Masa simpan berakhir: %1$s / Retention ended: %1$s',REPLACE(p.name,' / ',', ')),p.id
		FROM document_retention r JOIN retention_policies p ON p.id=r.policy_id JOIN document_versions v ON v.id=r.document_version_id JOIN documents d ON d.id=v.document_id
		WHERE r.status='ACTIVE' AND company_uses(r.company_id,'documents') AND r.expiry_date<=NOW() AND p.active AND v.disposed_at IS NULL AND (v.kept_until IS NULL OR v.kept_until<=CURRENT_DATE) AND NOT `+inForce+`
			AND NOT EXISTS (SELECT 1 FROM document_retention k WHERE k.document_version_id=v.id AND (k.expiry_date IS NULL OR k.expiry_date>NOW()))
			AND (NOT EXISTS (SELECT 1 FROM legal_holds h WHERE h.company_id=v.company_id AND h.status='ACTIVE') OR NOT document_version_held(v.id))
			AND NOT EXISTS (SELECT 1 FROM disposition_requests q WHERE q.document_version_id=v.id AND q.status IN ('PENDING','APPROVED'))
		ORDER BY v.id,r.expiry_date DESC ON CONFLICT DO NOTHING`, s.system); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE document_retention r SET status='EXPIRED' WHERE r.status='ACTIVE' AND r.expiry_date<=NOW() AND EXISTS (SELECT 1 FROM disposition_requests q WHERE q.document_version_id=r.document_version_id AND q.status IN ('PENDING','APPROVED'))`)
	return err
}

// ProcessRetentionAndDispositions is what the worker does every night.
func (s *Service) ProcessRetentionAndDispositions(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if s.automatic {
			// Nobody decides while the dates are worked out: a policy that begins to keep something has to be heard.
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('document_disposal',c.id)) FROM (SELECT id FROM companies ORDER BY id) c`); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT id FROM companies WHERE company_uses(id,'documents') ORDER BY id`) // where nobody can object, nothing goes
			if err != nil {
				return err
			}
			companies, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			for _, companyID := range companies {
				if err := s.schedule(ctx, tx, companyID, 0); err != nil {
					return err
				}
			}
		}
		return s.propose(ctx, tx)
	})
	return errors.Join(err, s.ExecuteApprovedDispositions(ctx))
}

// ExecuteApprovedDispositions disposes of what somebody has approved. One that fails is tried again the next time.
func (s *Service) ExecuteApprovedDispositions(ctx context.Context) error {
	rows, err := s.repo.pool.Query(ctx, `SELECT company_id,id FROM disposition_requests WHERE status='APPROVED' AND company_uses(company_id,'documents') ORDER BY executed_at NULLS FIRST,id LIMIT 500`)
	if err != nil {
		return err
	}
	requests, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ CompanyID, ID int64 }])
	if err != nil {
		return err
	}
	var failures []error
	for _, request := range requests {
		err := s.dispose(ctx, request.CompanyID, request.ID)
		if err == nil {
			continue
		}
		failures = append(failures, fmt.Errorf("disposition %d: %w", request.ID, err))
		// executed_at says when it was tried last, so that one that fails does not keep the others waiting.
		if _, noted := s.repo.pool.Exec(context.WithoutCancel(ctx), `UPDATE disposition_requests SET error_message=$2,executed_at=NOW() WHERE id=$1 AND company_id=$3 AND status='APPROVED'`, request.ID, shared.UserSafeMessage(err), request.CompanyID); noted != nil {
			failures = append(failures, noted)
		}
	}
	return errors.Join(failures...)
}

// oneAtATime keeps holds and disposals of a company apart: a hold covers everything that is there when it begins.
func oneAtATime(ctx context.Context, tx pgx.Tx, companyID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('document_disposal',$1))`, companyID)
	return err
}

// backToDecision asks again about disposals that were approved before something changed.
func backToDecision(ctx context.Context, tx pgx.Tx, companyID, only int64, why string) error {
	_, err := tx.Exec(ctx, `UPDATE disposition_requests SET status='PENDING',approved_by=NULL,approved_at=NULL,decided_by=NULL,decided_at=NULL,decision_note=NULL,error_message=$3
		WHERE status='APPROVED' AND company_id=$1 AND ($2=0 OR id=$2) AND ($2<>0 OR document_version_held(document_version_id))`, companyID, only, why)
	return err
}

// dispose removes the file of a version and the text that was read from it. The row of the version stays, with what
// the file was. The file goes first: if anything fails afterwards the next run finds none, and says so.
func (s *Service) dispose(ctx context.Context, companyID, request int64) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		var versionID int64
		if err := tx.QueryRow(ctx, `SELECT document_version_id FROM disposition_requests WHERE id=$1 AND company_id=$2`, request, companyID).Scan(&versionID); err != nil {
			return err
		}
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		// The document first, as for publishing: nobody brings it back while its file goes.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM documents d JOIN document_versions v ON v.document_id=d.id WHERE v.id=$1 FOR UPDATE OF d`, versionID); err != nil {
			return err
		}
		var documentID, blob, size, actor int64
		var key, checksum string
		var approved, used, held, kept, gone, others bool
		err := tx.QueryRow(ctx, `SELECT q.status='APPROVED',v.document_id,`+inForce+`,document_version_held(v.id),
				EXISTS (SELECT 1 FROM document_retention r WHERE r.document_version_id=v.id AND r.calculated_at>q.decided_at AND (r.expiry_date IS NULL OR r.expiry_date>NOW())),
				v.disposed_at IS NOT NULL,b.id,b.storage_key,b.size_bytes,COALESCE(b.checksum_sha256,''),COALESCE(q.decided_by,q.approved_by,q.requested_by),
				EXISTS (SELECT 1 FROM document_versions o WHERE o.blob_id=v.blob_id AND o.id<>v.id AND o.disposed_at IS NULL)
			FROM disposition_requests q JOIN document_versions v ON v.id=q.document_version_id JOIN documents d ON d.id=v.document_id JOIN storage_blobs b ON b.id=v.blob_id
			WHERE q.id=$1 FOR UPDATE OF q,v`, request).Scan(&approved, &documentID, &used, &held, &kept, &gone, &blob, &key, &size, &checksum, &actor, &others)
		switch {
		case err != nil:
			return err
		case !approved:
			return nil
		case held:
			return backToDecision(ctx, tx, companyID, request, underHold)
		case kept && !gone: // by a policy that nobody knew of when it was approved; if they approve again, they do
			return backToDecision(ctx, tx, companyID, request, keptSince)
		case used: // somebody has brought the document back; once it is out of use again it can be proposed again
			if _, err := tx.Exec(ctx, `UPDATE document_retention SET status='ACTIVE' WHERE document_version_id=$1 AND status='EXPIRED'`, versionID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE disposition_requests SET status='WITHDRAWN',decision_note=CONCAT_WS(' · ',decision_note,'Versinya berlaku lagi / The version is in force again') WHERE id=$1`, request)
			return err
		}
		if gone || others {
			key = ""
		}
		found, err := s.erase(ctx, tx, companyID, versionID, actor, &request, key)
		if err != nil {
			return err
		}
		by := actor
		if s.system > 0 {
			by = s.system
		}
		evidence, err := json.Marshal(map[string]any{"blob_id": blob, "sha256": checksum, "size_bytes": size, "file_deleted": found, "file_missing": !others && !gone && !found, "used_by_other_versions": others})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE disposition_requests SET status='EXECUTED',executed_at=NOW(),executed_by=$2,execution_evidence=$3,error_message=NULL WHERE id=$1`, request, by, evidence); err != nil {
			return err
		}
		return s.recordTx(ctx, tx, actor, "documents.disposed", companyID, documentID, map[string]any{"version_id": versionID, "request_id": request, "sha256": checksum})
	})
}

// erase removes the file of a version, unless key is empty, and everything that repeats what it said. The row of the
// version stays. found says whether the storage had the file.
func (s *Service) erase(ctx context.Context, tx pgx.Tx, companyID, versionID, actor int64, request *int64, key string) (found bool, err error) {
	// The rows first: what refuses to go keeps the file.
	if _, err := tx.Exec(ctx, `DELETE FROM doc_search_indices WHERE document_version_id=$1`, versionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE doc_ocr_jobs SET extracted_text=NULL WHERE document_version_id=$1 AND extracted_text IS NOT NULL`, versionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM document_comments WHERE document_version_id=$1 AND company_id=$2`, versionID, companyID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE document_versions SET status='ARCHIVED',disposed_at=NOW(),disposed_by=$2,disposition_request_id=$3 WHERE id=$1 AND disposed_at IS NULL`, versionID, actor, request); err != nil {
		return false, err
	}
	if key == "" {
		return false, nil
	}
	if s.storage == nil {
		return false, errors.New("documents: document storage is not configured")
	}
	var missing storage.ErrNotFound
	if err := s.storage.Delete(ctx, key); err != nil && !errors.As(err, &missing) {
		return false, err
	} else if err == nil {
		found = true
	}
	return found, nil
}

const keptSince = "Sejak disetujui, kebijakan lain masih menyimpannya; putuskan lagi / Another policy keeps it since the approval; decide again"
const underHold = "Ditahan setelah disetujui; putuskan lagi / Put on hold after the approval; decide again"

// Policy says how long versions of some documents are kept.
type Policy struct {
	ID                            int64
	Code, Name, Description, From string
	Days                          int
	Classification, Category      string
	Active                        bool
	Versions                      int // whose time it counts
	ClassificationID, CategoryID  int64
}

var policyCode = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{0,49}$`)

// AddPolicy adds a policy, for documents of a category or classification or both, or for all of the company.
func (s *Service) AddPolicy(ctx context.Context, companyID, actorID int64, p Policy) error {
	p.Code, p.Name, p.Description = strings.ToUpper(strings.TrimSpace(p.Code)), strings.TrimSpace(p.Name), strings.TrimSpace(p.Description)
	known := false
	for _, trigger := range Triggers {
		known = known || trigger == p.From
	}
	if !known || !policyCode.MatchString(p.Code) || p.Name == "" || len(p.Name) > 100 || p.Days < 1 || p.Days > 36500 {
		return ErrPolicyNew
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO retention_policies(company_id,code,name,description,trigger_event,retention_period_days,classification_ids,category_ids,created_by)
			SELECT $1,$2,$3,$4,$5,$6,CASE WHEN $7::bigint>0 THEN ARRAY[$7::bigint] END,CASE WHEN $8::bigint>0 THEN ARRAY[$8::bigint] END,$9
			WHERE ($7::bigint=0 OR EXISTS (SELECT 1 FROM document_classifications WHERE id=$7 AND company_id=$1)) AND ($8::bigint=0 OR EXISTS (SELECT 1 FROM document_categories WHERE id=$8 AND company_id=$1))
			ON CONFLICT DO NOTHING RETURNING id`, companyID, p.Code, p.Name, p.Description, p.From, p.Days, p.ClassificationID, p.CategoryID, actorID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPolicyNew
		}
		if err != nil {
			return err
		}
		if err := s.schedule(ctx, tx, companyID, 0); err != nil {
			return err
		}
		return s.recordAs(ctx, tx, actorID, "documents.retention_policy.added", "retention_policy", companyID, id, map[string]any{"code": p.Code, "days": p.Days, "from": p.From})
	})
}

// StopPolicy ends a policy. What it has proposed and nobody has decided is withdrawn.
func (s *Service) StopPolicy(ctx context.Context, companyID, actorID, id int64) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		done, err := tx.Exec(ctx, `UPDATE retention_policies SET active=FALSE WHERE id=$1 AND company_id=$2 AND active`, id, companyID)
		if err != nil || done.RowsAffected() == 0 {
			return err
		}
		if err := s.schedule(ctx, tx, companyID, 0); err != nil {
			return err
		}
		return s.recordAs(ctx, tx, actorID, "documents.retention_policy.stopped", "retention_policy", companyID, id, nil)
	})
}

// Hold keeps documents from being disposed of, whatever a policy says.
type Hold struct {
	ID                      int64
	Name, Why, Scope, What  string
	By                      string
	Since                   time.Time
	Active                  bool
	Versions                int
	ReleasedBy, ReleasedWhy string
	ReleasedAt              *time.Time
}

// PlaceHold puts everything in a scope under a hold. scope is COMPANY, CATEGORY:7, CLASSIFICATION:7 or DOCUMENT; for
// the last one number is that of the document.
func (s *Service) PlaceHold(ctx context.Context, companyID, actorID int64, name, why, scope, number string) error {
	name, why = strings.TrimSpace(name), strings.TrimSpace(why)
	if name == "" || len(name) > 200 {
		return ErrHoldNew
	}
	if why == "" {
		return ErrReasonMissing
	}
	kind, which, _ := strings.Cut(scope, ":")
	id, _ := strconv.ParseInt(which, 10, 64)
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		var hold int64
		err := tx.QueryRow(ctx, `INSERT INTO legal_holds(company_id,name,description,issued_by,scope_type,scope_id)
			SELECT $1,$2,$3,$4,$5,x.id FROM (SELECT $1::bigint AS id WHERE $5='COMPANY'
				UNION ALL SELECT id FROM document_categories WHERE $5='CATEGORY' AND id=$6 AND company_id=$1
				UNION ALL SELECT id FROM document_classifications WHERE $5='CLASSIFICATION' AND id=$6 AND company_id=$1
				UNION ALL SELECT id FROM documents WHERE $5='DOCUMENT' AND document_number=$7 AND company_id=$1) x RETURNING id`, companyID, name, why, actorID, kind, id, strings.TrimSpace(number)).Scan(&hold)
		var pg *pgconn.PgError
		if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && pg.Code == "23505" {
			return ErrHoldNew
		}
		if err != nil {
			return err
		}
		if err := backToDecision(ctx, tx, companyID, 0, underHold); err != nil {
			return err
		}
		return s.recordAs(ctx, tx, actorID, "documents.hold.placed", "legal_hold", companyID, hold, map[string]any{"name": name, "scope": scope, "why": why})
	})
}

// ReleaseHold lets go of what a hold kept. Nothing is disposed of by that alone.
func (s *Service) ReleaseHold(ctx context.Context, companyID, actorID, id int64, why string) error {
	if why = strings.TrimSpace(why); why == "" {
		return ErrReasonMissing
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `UPDATE legal_holds SET status='RELEASED',released_by=$3,released_at=NOW(),released_reason=$4 WHERE id=$1 AND company_id=$2 AND status='ACTIVE'`, id, companyID, actorID, why)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrHoldOver
		}
		return s.recordAs(ctx, tx, actorID, "documents.hold.released", "legal_hold", companyID, id, map[string]any{"why": why})
	})
}

// Propose asks to dispose of a version that no policy has brought up. Somebody else decides. early says that it is
// meant to go before a policy or a decision lets it.
func (s *Service) Propose(ctx context.Context, companyID, actorID, versionID int64, why string, early bool) error {
	if why = strings.TrimSpace(why); why == "" {
		return ErrReasonMissing
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		documentID, err := s.disposable(ctx, tx, companyID, versionID)
		if err != nil {
			return err
		}
		var kept bool
		if err := tx.QueryRow(ctx, `SELECT document_version_kept($1)`, versionID).Scan(&kept); err != nil {
			return err
		}
		if kept && !early {
			return ErrKept
		}
		done, err := tx.Exec(ctx, `INSERT INTO disposition_requests(company_id,document_version_id,requested_by,reason)
			SELECT $1,$2,$3,$4 WHERE NOT EXISTS (SELECT 1 FROM disposition_requests WHERE document_version_id=$2 AND status IN ('PENDING','APPROVED'))`, companyID, versionID, actorID, why)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrProposed
		}
		return s.recordTx(ctx, tx, actorID, "documents.disposal.proposed", companyID, documentID, map[string]any{"version_id": versionID, "why": why, "earlier_than_kept": kept})
	})
}

// disposable locks a version and says why it cannot be disposed of, if so.
func (s *Service) disposable(ctx context.Context, tx pgx.Tx, companyID, versionID int64) (documentID int64, err error) {
	var used, held, gone bool
	err = tx.QueryRow(ctx, `SELECT d.id,`+inForce+`,document_version_held(v.id),v.disposed_at IS NOT NULL FROM document_versions v JOIN documents d ON d.id=v.document_id WHERE v.id=$1 AND v.company_id=$2 FOR NO KEY UPDATE OF v`, versionID, companyID).Scan(&documentID, &used, &held, &gone)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrDocumentVersionNotFound
	case err != nil:
		return 0, err
	case gone:
		return 0, ErrDisposed
	case used:
		return 0, ErrInForce
	case held:
		return 0, ErrHeld
	}
	return documentID, nil
}

// DecisionError names the version that a decision was refused for.
type DecisionError struct {
	Version string
	Err     error
}

func (e *DecisionError) Error() string { return e.Version + ": " + e.Err.Error() }
func (e *DecisionError) Unwrap() error { return e.Err }

// Decide approves the disposal of some versions, or keeps them until a day: all of them or none. Whoever proposed one
// does not decide it.
func (s *Service) Decide(ctx context.Context, companyID, actorID int64, requests []int64, approve bool, note string, until time.Time) error {
	note = strings.TrimSpace(note)
	switch {
	case len(requests) == 0:
		return ErrNothingChosen
	case !approve && note == "":
		return ErrReasonMissing
	case !approve && !until.After(shared.BusinessToday()):
		return ErrKeepUntil
	}
	requests = slices.Clone(requests)
	slices.Sort(requests)
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		for _, request := range slices.Compact(requests) {
			if err := s.decide(ctx, tx, companyID, actorID, request, approve, note, until); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) decide(ctx context.Context, tx pgx.Tx, companyID, actorID, request int64, approve bool, note string, until time.Time) error {
	var versionID, proposer int64
	var policy *int64
	var status, name string
	err := tx.QueryRow(ctx, `SELECT q.document_version_id,q.requested_by,q.policy_id,q.status,d.document_number||' v'||v.version_number FROM disposition_requests q JOIN document_versions v ON v.id=q.document_version_id JOIN documents d ON d.id=v.document_id WHERE q.id=$1 AND q.company_id=$2 FOR UPDATE OF q`, request, companyID).Scan(&versionID, &proposer, &policy, &status, &name)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrDocumentVersionNotFound
	case err != nil:
		return err
	case status != "PENDING":
		return &DecisionError{name, ErrDecided}
	case policy == nil && proposer == actorID:
		return &DecisionError{name, ErrOwnProposal}
	}
	action, state := "documents.disposal.refused", "REJECTED"
	if approve {
		if _, err := s.disposable(ctx, tx, companyID, versionID); err != nil {
			return &DecisionError{name, err}
		}
		action, state = "documents.disposal.approved", "APPROVED"
	} else {
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET kept_until=$2 WHERE id=$1`, versionID, until); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE document_retention SET status='ACTIVE' WHERE document_version_id=$1 AND status='EXPIRED'`, versionID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE disposition_requests SET status=$2::text,decided_by=$3::bigint,decided_at=NOW(),decision_note=NULLIF($4,''),error_message=NULL,approved_by=CASE WHEN $2::text='APPROVED' THEN $3::bigint END,approved_at=CASE WHEN $2::text='APPROVED' THEN NOW() END WHERE id=$1`, request, state, actorID, note); err != nil {
		return err
	}
	return s.recordAs(ctx, tx, actorID, action, "disposition_request", companyID, request, map[string]any{"version_id": versionID, "note": note})
}

// Reopen takes an approval back, as long as the file is there.
func (s *Service) Reopen(ctx context.Context, companyID, actorID, request int64) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := oneAtATime(ctx, tx, companyID); err != nil {
			return err
		}
		var approved bool
		err := tx.QueryRow(ctx, `SELECT status='APPROVED' FROM disposition_requests WHERE id=$1 AND company_id=$2 FOR UPDATE`, request, companyID).Scan(&approved)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDocumentVersionNotFound
		}
		if err != nil {
			return err
		}
		if !approved {
			return ErrNotApproved
		}
		if err := backToDecision(ctx, tx, companyID, request, ""); err != nil {
			return err
		}
		return s.recordAs(ctx, tx, actorID, "documents.disposal.reopened", "disposition_request", companyID, request, nil)
	})
}

func (s *Service) recordAs(ctx context.Context, tx pgx.Tx, actorID int64, action, entity string, companyID, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// Disposal is a proposal to dispose of a version, or what became of it.
type Disposal struct {
	ID, DocumentID        int64
	Number, Title         string
	Version               int
	Reason, By, Status    string
	At                    time.Time
	Held, Own             bool
	DecidedBy, Note       string
	Problem               string
	DecidedAt, ExecutedAt *time.Time
	Until                 *time.Time // still kept until then
	Waits                 string     // the policy that keeps it without an end for now
	Uses                  string     // what else refers to the document
	Missing               bool       // there was no file when it was to be deleted
}

// Governance is the page of retention, holds and disposal.
type Governance struct {
	Open, Approved, Done     []Disposal
	Waiting, WaitingForNight int
	Newer, Older             int
	More                     bool
	Holds                    []Hold
	Policies                 []Policy
}

const proposalsPerPage = 100

// Governance reads it, with one page of the proposals.
func (s *Service) Governance(ctx context.Context, companyID, viewerID int64, page int) (g Governance, err error) {
	page = min(max(page, 1), 100000)
	g.Newer, g.Older = page-1, page+1
	if err := s.repo.pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE status='PENDING')::int,COUNT(*) FILTER (WHERE status='APPROVED')::int FROM disposition_requests WHERE company_id=$1 AND status IN ('PENDING','APPROVED')`, companyID).Scan(&g.Waiting, &g.WaitingForNight); err != nil {
		return g, err
	}
	const disposals = ` q.id,d.id,d.document_number,d.title,v.version_number,q.reason,CASE WHEN q.policy_id IS NULL THEN COALESCE(NULLIF(u.name,''),u.email) ELSE '' END,q.status,q.created_at,q.status='PENDING' AND document_version_held(v.id),q.policy_id IS NULL AND q.requested_by=$2,
			COALESCE(NULLIF(b.name,''),b.email,''),COALESCE(q.decision_note,''),COALESCE(q.error_message,''),q.decided_at,CASE WHEN q.status='EXECUTED' THEN q.executed_at END,(SELECT x.until FROM (SELECT ` + keptUntil + ` AS until) x WHERE x.until>NOW() AND v.disposed_at IS NULL),CASE WHEN v.disposed_at IS NULL THEN ` + waitsFor + ` ELSE '' END,
			CONCAT_WS(', ',(SELECT 'Klaim biaya / Expense claim '||STRING_AGG(e.id::text,', ') FROM hr_expense_claims e WHERE e.document_id=d.id HAVING COUNT(*)>0),(SELECT 'Lampiran catatan bisnis / Attached to a business record' WHERE EXISTS (SELECT 1 FROM document_links l WHERE l.document_version_id=v.id AND l.removed_at IS NULL))),COALESCE((q.execution_evidence->>'file_missing')::boolean,FALSE)
		FROM disposition_requests q JOIN document_versions v ON v.id=q.document_version_id JOIN documents d ON d.id=v.document_id JOIN users u ON u.id=q.requested_by LEFT JOIN users b ON b.id=q.decided_by WHERE q.company_id=$1 AND `
	read := func(rows pgx.Rows, err error) ([]Disposal, error) {
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToStructByPos[Disposal])
	}
	if g.Open, err = read(s.repo.pool.Query(ctx, `SELECT`+disposals+`q.id IN (SELECT id FROM disposition_requests WHERE company_id=$1 AND status='PENDING' ORDER BY id LIMIT $3 OFFSET $4) ORDER BY q.id`, companyID, viewerID, proposalsPerPage+1, (page-1)*proposalsPerPage)); err != nil {
		return g, err
	}
	if g.More = len(g.Open) > proposalsPerPage; g.More {
		g.Open = g.Open[:proposalsPerPage]
	}
	// Those that failed come first.
	if g.Approved, err = read(s.repo.pool.Query(ctx, `SELECT`+disposals+`q.status='APPROVED' ORDER BY q.error_message IS NULL,q.id LIMIT 100`, companyID, viewerID)); err != nil {
		return g, err
	}
	if g.Done, err = read(s.repo.pool.Query(ctx, `SELECT`+disposals+`q.status NOT IN ('PENDING','APPROVED') ORDER BY COALESCE(q.executed_at,q.decided_at,q.created_at) DESC,q.id DESC LIMIT 50`, companyID, viewerID)); err != nil {
		return g, err
	}
	rows, err := s.repo.pool.Query(ctx, `SELECT h.id,h.name,COALESCE(h.description,''),h.scope_type,COALESCE((SELECT name FROM document_categories WHERE h.scope_type='CATEGORY' AND id=h.scope_id),(SELECT name FROM document_classifications WHERE h.scope_type='CLASSIFICATION' AND id=h.scope_id),(SELECT document_number||' '||title FROM documents WHERE h.scope_type='DOCUMENT' AND id=h.scope_id),''),
			COALESCE(NULLIF(u.name,''),u.email),h.issued_at,h.status='ACTIVE',CASE WHEN h.status='ACTIVE' THEN (SELECT COUNT(*) FROM document_versions v JOIN documents d ON d.id=v.document_id WHERE v.company_id=h.company_id AND v.disposed_at IS NULL AND (h.scope_type IN ('COMPANY','ALL') OR h.scope_type='DOCUMENT' AND h.scope_id=d.id OR h.scope_type='DOCUMENT_VERSION' AND h.scope_id=v.id
				OR h.scope_type='CATEGORY' AND d.category_id IN (SELECT c.id FROM document_categories c WHERE c.company_id=h.company_id AND h.scope_id=ANY(document_category_path(c.id))) OR h.scope_type='CLASSIFICATION' AND h.scope_id IN (v.classification_id,d.classification_id))) ELSE 0 END::int,
			COALESCE(NULLIF(r.name,''),r.email,''),COALESCE(h.released_reason,''),h.released_at
		FROM legal_holds h JOIN users u ON u.id=h.issued_by LEFT JOIN users r ON r.id=h.released_by WHERE h.company_id=$1 ORDER BY h.status,h.id DESC LIMIT 100`, companyID)
	if err != nil {
		return g, err
	}
	if g.Holds, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Hold]); err != nil {
		return g, err
	}
	if rows, err = s.repo.pool.Query(ctx, `SELECT p.id,p.code,p.name,COALESCE(p.description,''),p.trigger_event,p.retention_period_days,COALESCE((SELECT STRING_AGG(name,', ') FROM document_classifications WHERE id=ANY(p.classification_ids)),''),COALESCE((SELECT STRING_AGG(name,', ') FROM document_categories WHERE id=ANY(p.category_ids)),''),
			p.active,(SELECT COUNT(*) FROM document_retention r JOIN document_versions v ON v.id=r.document_version_id AND v.disposed_at IS NULL WHERE r.policy_id=p.id)::int,0::bigint,0::bigint
		FROM retention_policies p WHERE p.company_id=$1 ORDER BY p.active DESC,p.code LIMIT 200`, companyID); err != nil {
		return g, err
	}
	g.Policies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Policy])
	return g, err
}

// Fate says what becomes of a version: until when it is kept, and whether it was disposed of.
type Fate struct {
	Until          *time.Time
	Held, Proposed bool
	Disposed       *time.Time
	Disposable     bool
	Early          bool   // it is still to be kept
	Waits          string // the policy that keeps it and whose time has not begun
}

// Fates returns that of each version of a document.
func (s *Service) Fates(ctx context.Context, companyID, documentID int64) (map[int64]Fate, error) {
	rows, err := s.repo.pool.Query(ctx, `SELECT v.id,`+keptUntil+`,document_version_held(v.id),
			EXISTS (SELECT 1 FROM disposition_requests q WHERE q.document_version_id=v.id AND q.status IN ('PENDING','APPROVED')),v.disposed_at,NOT `+inForce+`,document_version_kept(v.id),`+waitsFor+`
		FROM document_versions v JOIN documents d ON d.id=v.document_id WHERE v.document_id=$2 AND v.company_id=$1`, companyID, documentID)
	if err != nil {
		return nil, err
	}
	out := map[int64]Fate{}
	var id int64
	var f Fate
	_, err = pgx.ForEachRow(rows, []any{&id, &f.Until, &f.Held, &f.Proposed, &f.Disposed, &f.Disposable, &f.Early, &f.Waits}, func() error {
		out[id] = f
		return nil
	})
	return out, err
}
