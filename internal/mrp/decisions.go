package mrp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A company can say that something in production waits for a decision: which event, how many steps the decision has and
// who takes each of them. As long as no such policy is in force, nothing waits.
//
// A decision goes by the policy as it was when somebody asked for it. One person decides one step, and nobody what they
// have asked for. A record is locked before its decision is, here as in whatever a decision protects.

// Events that can wait for a decision.
const (
	EventBOMApprove   = "BOM_APPROVE"
	EventOrderRelease = "ORDER_RELEASE"
	EventOrderReceive = "ORDER_RECEIVE"
	EventOrderClose   = "ORDER_CLOSE"
)

// DecisionEvent describes one of them.
type DecisionEvent struct {
	Code, Label string
	RecordType  string
	states      []string // of the record, in which it can happen
	// asItIs says that the decision is about the record as it was: when that has changed, it does not count.
	asItIs bool
}

// DecisionEvents lists them in the order of the work.
var DecisionEvents = []DecisionEvent{
	{EventBOMApprove, "Resep disetujui / A recipe is approved", "BOM", []string{"DRAFT"}, true},
	{EventOrderRelease, "Perintah produksi dirilis / A production order is released", "WORK_ORDER", []string{"DRAFT"}, true},
	{EventOrderReceive, "Barang jadi diterima / Finished goods are received", "WORK_ORDER", []string{"RELEASED", "IN_PROGRESS"}, false},
	{EventOrderClose, "Perintah produksi ditutup / A production order is closed", "WORK_ORDER", []string{"RELEASED", "IN_PROGRESS", "COMPLETED"}, false},
}

func decisionEvent(code string) (DecisionEvent, bool) {
	i := slices.IndexFunc(DecisionEvents, func(e DecisionEvent) bool { return e.Code == code })
	if i < 0 {
		return DecisionEvent{}, false
	}
	return DecisionEvents[i], true
}

// What a step takes as evidence.
const (
	EvidenceNone      = "NONE"
	EvidenceReference = "REFERENCE"
	EvidenceFile      = "FILE"
	EvidenceAny       = "ANY"
)

// What happens when nobody has decided a step in time.
const (
	TimeoutWait   = "WAIT"
	TimeoutLapse  = "LAPSE"
	TimeoutOthers = "OTHERS"
)

const (
	maxDecisionSteps = 5
	// MaxEvidence is the largest file, as in the table.
	MaxEvidence = 10 << 20
)

// DecisionStep is one of the steps of a policy.
type DecisionStep struct {
	Name     string   `json:"name"`
	Roles    []string `json:"roles"`
	Evidence string   `json:"evidence"`
	People   int      `json:"-"` // of the company who have one of the roles
}

// DecisionRule is what a decision goes by. The names are those of the columns of mrp_decision_policies.
type DecisionRule struct {
	Name          string         `json:"name"`
	Steps         []DecisionStep `json:"steps"`
	TimeoutHours  int            `json:"timeout_hours"`
	OnTimeout     string         `json:"on_timeout"`
	OtherRoles    []string       `json:"other_roles"`
	RetentionDays int            `json:"retention_days"`
}

// DecisionPolicy says what a company wants decided before an event.
type DecisionPolicy struct {
	DecisionEvent
	DecisionRule
	Active bool
	Seen   string // the state that a page shows; empty as long as there is none
}

// Decision is one that somebody has asked for.
type Decision struct {
	ID              int64
	Event           string
	RecordID        int64
	Record, Product string
	RecordHash      string
	Recipe, Steps   string // the versions that a draft would get
	Rule            DecisionRule
	Step            int
	Status          string
	Due             *time.Time
	Overdue         bool
	Note            string
	AskedBy, Maker  int64 // who asked, and who made the order or recipe
	Asker           string
	AskedAt         time.Time
	ClosedAt        *time.Time
	Votes           []DecisionVote
	Evidence        []DecisionEvidence
	WaitsFor, Label string // the name of the step, and that of the event
	RecordType      string
	Mine            bool // the one who looks at it may decide
}

// DecisionVote is a step that was decided.
type DecisionVote struct {
	Step      int
	Approved  bool
	Reason    string
	DecidedBy int64
	Who       string
	At        time.Time
}

// DecisionEvidence is a file or a reference.
type DecisionEvidence struct {
	ID                  int64
	Step                int
	Reference, FileName string
	Size                int64
	SHA256              string
	Who                 string
	At                  time.Time
}

// Evidence is what somebody adds to a step.
type Evidence struct {
	Reference, FileName string
	Content             []byte
}

// DecisionService keeps the policies and takes the decisions.
type DecisionService struct {
	pool   *pgxpool.Pool
	signer *ComplianceService
}

// NewDecisionService returns a service whose decisions are signed through signer.
func NewDecisionService(pool *pgxpool.Pool, signer *ComplianceService) *DecisionService {
	return &DecisionService{pool: pool, signer: signer}
}

// plain keeps " / " for what separates the two languages.
func plain(text string) string { return strings.ReplaceAll(strings.TrimSpace(text), " / ", "/") }

// Policies returns the policy of every event, also where there is none.
func (s *DecisionService) Policies(ctx context.Context, companyID int64) ([]DecisionPolicy, error) {
	rows, err := s.pool.Query(ctx, `SELECT event,active,to_jsonb(p),MD5(p::text) FROM mrp_decision_policies p WHERE company_id=$1`, companyID)
	if err != nil {
		return nil, err
	}
	list := make([]DecisionPolicy, len(DecisionEvents))
	for i, event := range DecisionEvents {
		list[i].DecisionEvent = event
	}
	var event, seen string
	var active bool
	var rule []byte
	if _, err := pgx.ForEachRow(rows, []any{&event, &active, &rule, &seen}, func() error {
		i := slices.IndexFunc(DecisionEvents, func(e DecisionEvent) bool { return e.Code == event })
		if i < 0 {
			return nil
		}
		list[i].Active, list[i].Seen = active, seen
		return json.Unmarshal(rule, &list[i].DecisionRule)
	}); err != nil {
		return nil, err
	}
	for i := range list {
		for j := range list[i].Steps {
			if list[i].Steps[j].People, err = s.signer.holders(ctx, companyID, list[i].Steps[j].Roles); err != nil {
				return nil, err
			}
		}
	}
	return list, nil
}

func (r DecisionRule) check() error {
	switch {
	case r.Name == "" || utf8.RuneCountInString(r.Name) > 100:
		return refuse("Beri nama keputusannya, paling banyak 100 huruf / Give the decision a name of at most 100 letters")
	case len(r.Steps) == 0 || len(r.Steps) > maxDecisionSteps:
		return refuse("Sebuah keputusan punya satu sampai lima langkah / A decision has one to five steps")
	case r.TimeoutHours < 0 || r.TimeoutHours > 8760:
		return refuse("Batas waktu adalah 0 sampai 8760 jam / The time limit is 0 to 8760 hours")
	case r.OnTimeout != TimeoutWait && r.OnTimeout != TimeoutLapse && r.OnTimeout != TimeoutOthers:
		return refuse("Pilih apa yang terjadi setelah batas waktu / Choose what happens after the time limit")
	case r.OnTimeout != TimeoutWait && r.TimeoutHours == 0:
		return refuse("Isi berapa jam batas waktunya / Enter after how many hours that happens")
	case r.OnTimeout == TimeoutOthers && len(r.OtherRoles) == 0:
		return refuse("Pilih peran lain yang boleh memutuskan setelah batas waktu / Choose the other roles that may decide after the time limit")
	case r.RetentionDays < 0 || r.RetentionDays > 36500:
		return refuse("Masa simpan adalah 0 sampai 36500 hari / Records are kept for 0 to 36500 days")
	}
	for _, step := range r.Steps {
		if step.Name == "" || utf8.RuneCountInString(step.Name) > 100 {
			return refuse("Beri nama setiap langkah, paling banyak 100 huruf / Give every step a name of at most 100 letters")
		}
		if len(step.Roles) == 0 {
			return refuse(fmt.Sprintf("Pilih siapa yang memutuskan langkah %s / Choose who decides the step %s", step.Name, step.Name))
		}
		if !slices.Contains([]string{EvidenceNone, EvidenceReference, EvidenceFile, EvidenceAny}, step.Evidence) {
			return refuse("Pilih bukti yang diperlukan / Choose the evidence that is needed")
		}
	}
	return nil
}

// SavePolicy says what has to be decided before an event from now on. Decisions that somebody has asked for go by the
// policy of that time.
func (s *DecisionService) SavePolicy(ctx context.Context, companyID, actorID int64, policy DecisionPolicy) error {
	if _, ok := decisionEvent(policy.Code); !ok {
		return refuse("Pilih peristiwanya / Choose the event")
	}
	policy.Name = plain(policy.Name)
	roles := append([]string{}, policy.OtherRoles...)
	for i := range policy.Steps {
		policy.Steps[i].Name = plain(policy.Steps[i].Name)
		roles = append(roles, policy.Steps[i].Roles...)
	}
	if err := policy.check(); err != nil {
		return err
	}
	steps, err := json.Marshal(policy.Steps)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mrp-decision-policies',$1))`, companyID); err != nil {
			return err
		}
		var known bool
		var seen string
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM unnest($1::text[]) n WHERE n NOT IN (SELECT name FROM roles)),COALESCE((SELECT MD5(p::text) FROM mrp_decision_policies p WHERE p.company_id=$2 AND p.event=$3),'')`, roles, companyID, policy.Code).Scan(&known, &seen); err != nil {
			return err
		}
		if !known {
			return refuse("Peran ini tidak ada / There is no such role")
		}
		if seen != policy.Seen {
			return refuse("Kebijakan ini baru saja diubah orang lain. Periksa isinya, lalu simpan lagi. / Somebody else has just changed this policy. Look at it, and save again.")
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO mrp_decision_policies(company_id,event,name,active,steps,timeout_hours,on_timeout,other_roles,retention_days,updated_by) VALUES($1,$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10)
			ON CONFLICT (company_id,event) DO UPDATE SET name=EXCLUDED.name,active=EXCLUDED.active,steps=EXCLUDED.steps,timeout_hours=EXCLUDED.timeout_hours,on_timeout=EXCLUDED.on_timeout,other_roles=EXCLUDED.other_roles,retention_days=EXCLUDED.retention_days,updated_by=EXCLUDED.updated_by,updated_at=NOW() RETURNING id`,
			companyID, policy.Code, policy.Name, policy.Active, string(steps), policy.TimeoutHours, policy.OnTimeout, append([]string{}, policy.OtherRoles...), policy.RetentionDays, actorID).Scan(&id); err != nil {
			return err
		}
		return recordEvent(ctx, tx, companyID, actorID, "DECISION_POLICY", id, "POLICY_CHANGED", map[string]any{"event": policy.Code, "active": policy.Active, "rule": policy.DecisionRule})
	})
}

// A step that waits longer than its policy says has lapsed at that moment, whether or not somebody has written it down.
const (
	decisionDue    = `CASE WHEN (d.rule->>'timeout_hours')::int>0 AND d.status='OPEN' THEN d.step_since+MAKE_INTERVAL(hours=>(d.rule->>'timeout_hours')::int) END`
	decisionStatus = `CASE WHEN d.rule->>'on_timeout'='LAPSE' AND COALESCE(` + decisionDue + `<=NOW(),FALSE) THEN 'LAPSED' ELSE d.status END`
	decisionQuery  = `SELECT d.id,d.event,COALESCE(d.bom_id,d.work_order_id),COALESCE(o.number,p.sku||' '||b.version),p.sku||' · '||p.name,d.record_hash,d.recipe,d.steps,d.rule,d.step,` + decisionStatus + `,` + decisionDue + `,COALESCE(` + decisionDue + `<=NOW(),FALSE),
		d.note,d.asked_by,COALESCE(o.created_by,b.created_by,0),COALESCE(NULLIF(u.name,''),u.email,''),d.asked_at,d.closed_at
		FROM mrp_decisions d LEFT JOIN mrp_boms b ON b.id=d.bom_id LEFT JOIN mrp_work_orders o ON o.id=d.work_order_id JOIN products p ON p.id=COALESCE(o.product_id,b.product_id) JOIN users u ON u.id=d.asked_by WHERE d.company_id=$1`
)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// decisions reads those of a query that begins with decisionQuery.
func (s *DecisionService) decisions(ctx context.Context, q querier, query string, args ...any) ([]Decision, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Decision, error) {
		var d Decision
		err := row.Scan(&d.ID, &d.Event, &d.RecordID, &d.Record, &d.Product, &d.RecordHash, &d.Recipe, &d.Steps, &d.Rule, &d.Step, &d.Status, &d.Due, &d.Overdue, &d.Note, &d.AskedBy, &d.Maker, &d.Asker, &d.AskedAt, &d.ClosedAt)
		if event, ok := decisionEvent(d.Event); ok {
			d.Label, d.RecordType = event.Label, event.RecordType
		}
		if d.Step <= len(d.Rule.Steps) {
			d.WaitsFor = d.Rule.Steps[d.Step-1].Name
		}
		return d, err
	})
}

// load reads a decision with its votes and evidence; lock holds it.
func (s *DecisionService) load(ctx context.Context, tx pgx.Tx, companyID, id int64, lock bool) (Decision, error) {
	query := decisionQuery + ` AND d.id=$2`
	if lock {
		query = decisionQuery + ` AND d.id=$2 FOR UPDATE OF d`
	}
	found, err := s.decisions(ctx, tx, query, companyID, id)
	if err != nil {
		return Decision{}, err
	}
	if len(found) == 0 {
		return Decision{}, ErrNotFound
	}
	d := found[0]
	rows, err := tx.Query(ctx, `SELECT v.step,v.approved,v.reason,v.decided_by,COALESCE(NULLIF(u.name,''),u.email,''),v.decided_at FROM mrp_decision_votes v JOIN users u ON u.id=v.decided_by WHERE v.decision_id=$1 AND v.company_id=$2 ORDER BY v.step`, id, companyID)
	if err != nil {
		return Decision{}, err
	}
	if d.Votes, err = pgx.CollectRows(rows, pgx.RowToStructByPos[DecisionVote]); err != nil {
		return Decision{}, err
	}
	rows, err = tx.Query(ctx, `SELECT e.id,e.step,e.reference,e.file_name,COALESCE(OCTET_LENGTH(e.content),0)::bigint,e.sha256,COALESCE(NULLIF(u.name,''),u.email,''),e.added_at FROM mrp_decision_evidence e JOIN users u ON u.id=e.added_by WHERE e.decision_id=$1 AND e.company_id=$2 ORDER BY e.id`, id, companyID)
	if err != nil {
		return Decision{}, err
	}
	d.Evidence, err = pgx.CollectRows(rows, pgx.RowToStructByPos[DecisionEvidence])
	return d, err
}

// mayDecide refuses, with the reason, whoever does not take the step that is waiting.
func (s *DecisionService) mayDecide(ctx context.Context, tx pgx.Tx, companyID, userID int64, d Decision) error {
	switch {
	case d.Status == "LAPSED":
		return refuse("Batas waktunya sudah lewat; keputusan ini harus diminta lagi / Its time has run out; the decision has to be asked for again")
	case d.Status != "OPEN":
		return refuse("Keputusan ini sudah selesai / This decision is closed")
	case d.AskedBy == userID:
		return refuse("Siapa yang meminta keputusan tidak ikut memutuskan / Whoever asks for a decision does not take part in it")
	case d.Maker == userID:
		return refuse("Siapa yang membuat perintah atau resep ini tidak ikut memutuskan, juga bila orang lain yang meminta / Whoever made this order or recipe does not take part in the decision, also if somebody else asks for it")
	case slices.ContainsFunc(d.Votes, func(v DecisionVote) bool { return v.DecidedBy == userID }):
		return refuse("Satu orang memutuskan satu langkah saja / One person decides one step only")
	}
	roles := d.Rule.Steps[d.Step-1].Roles
	if d.Overdue && d.Rule.OnTimeout == TimeoutOthers {
		roles = slices.Concat(roles, d.Rule.OtherRoles)
	}
	err := s.signer.validateSignatureActor(ctx, tx, companyID, userID, roles)
	if errors.Is(err, ErrSignerNotApprover) {
		names := plain(strings.Join(roles, ", "))
		return refuse(fmt.Sprintf("Langkah ini diputuskan oleh peran %s / This step is decided by the role %s", names, names))
	}
	return err
}

// Get returns a decision, and why the one who looks at it does not take the step that is waiting: empty if they may.
func (s *DecisionService) Get(ctx context.Context, companyID, userID, id int64) (d Decision, whyNot error, err error) {
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if d, err = s.load(ctx, tx, companyID, id, false); err != nil {
			return err
		}
		whyNot = s.mayDecide(ctx, tx, companyID, userID, d)
		if whyNot != nil && !errors.Is(whyNot, ErrInvalidState) {
			return whyNot
		}
		return nil
	})
	return d, whyNot, err
}

const listedDecisions = 100

// List returns decisions, those that wait first. waiting leaves out what is closed.
func (s *DecisionService) List(ctx context.Context, companyID, userID int64, waiting bool, page int) (list []Decision, more bool, err error) {
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		list, err = s.decisions(ctx, tx, decisionQuery+` AND (NOT $2 OR `+decisionStatus+`='OPEN') ORDER BY `+decisionStatus+`='OPEN' DESC,d.id DESC LIMIT $3 OFFSET $4`, companyID, waiting, listedDecisions+1, (page-1)*listedDecisions)
		if err != nil {
			return err
		}
		if more = len(list) > listedDecisions; more {
			list = list[:listedDecisions]
		}
		for i := range list {
			d := &list[i]
			if d.Status != "OPEN" {
				continue
			}
			full, err := s.load(ctx, tx, companyID, d.ID, false)
			if err != nil {
				return err
			}
			err = s.mayDecide(ctx, tx, companyID, userID, full)
			if err != nil && !errors.Is(err, ErrInvalidState) {
				return err
			}
			d.Mine = err == nil
		}
		return nil
	})
	return list, more, err
}

// AskInput is what somebody wants to have decided. Record is what people call it.
type AskInput struct {
	CompanyID, UserID   int64
	Event, Record, Note string
	Evidence            Evidence
}

// Ask asks for the decision that an event waits for.
func (s *DecisionService) Ask(ctx context.Context, in AskInput) (id int64, err error) {
	event, ok := decisionEvent(in.Event)
	if !ok {
		return 0, refuse("Pilih peristiwanya / Choose the event")
	}
	record, err := s.signer.FindRecord(ctx, in.CompanyID, event.RecordType, in.Record)
	if errors.Is(err, ErrNotFound) {
		return 0, refuse("Nomor ini tidak ditemukan / That number was not found")
	}
	if err != nil {
		return 0, err
	}
	if in.Note = strings.TrimSpace(in.Note); utf8.RuneCountInString(in.Note) > decisionReasonMax {
		return 0, refuse("Catatan paling banyak 500 huruf / The note has at most 500 letters")
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		snapshot, plan, err := loadWithRelease(ctx, tx, in.CompanyID, event.RecordType, record, true)
		if err != nil {
			return err
		}
		status, err := recordStatus(ctx, tx, in.CompanyID, event, record)
		if err != nil {
			return err
		}
		if !slices.Contains(event.states, status) {
			return refuse("Dalam keadaannya sekarang hal ini tidak dapat terjadi, jadi tidak ada yang diputuskan / This cannot happen to it as it is now, so there is nothing to decide")
		}
		if err := s.lapse(ctx, tx, in.UserID, in.CompanyID, record); err != nil {
			return err
		}
		gate, err := gateOf(ctx, tx, in.CompanyID, event, record, snapshot.Hash)
		if err != nil {
			return err
		}
		switch {
		case gate == nil:
			return refuse("Untuk ini tidak diperlukan keputusan / No decision is needed for this")
		case gate.Status == "OPEN":
			return refuse("Keputusan ini sudah diminta dan masih ditunggu / This decision has been asked for and is still waiting")
		case gate.Passed():
			return refuse("Keputusan ini sudah disetujui / This decision has been approved")
		}
		if plan == nil {
			plan = &releasePlan{}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO mrp_decisions(company_id,event,bom_id,work_order_id,record_hash,rule,note,asked_by,recipe,steps)
			SELECT p.company_id,p.event,CASE WHEN p.event='BOM_APPROVE' THEN $3::bigint END,CASE WHEN p.event<>'BOM_APPROVE' THEN $3::bigint END,$4,to_jsonb(p)-ARRAY['id','company_id','event','active','updated_by','updated_at'],$5,$6,$7,$8
			FROM mrp_decision_policies p WHERE p.company_id=$1 AND p.event=$2 RETURNING id`, in.CompanyID, in.Event, record, snapshot.Hash, in.Note, in.UserID, plan.Recipe, plan.Steps).Scan(&id); err != nil {
			return err
		}
		if err := addEvidence(ctx, tx, in.CompanyID, in.UserID, id, 1, in.Evidence); err != nil {
			return err
		}
		return recordEvent(ctx, tx, in.CompanyID, in.UserID, event.RecordType, record, "DECISION_ASKED", map[string]any{"decision_id": id, "event": in.Event, "gate": gate.Name, "note": in.Note})
	})
	return id, err
}

func recordStatus(ctx context.Context, tx pgx.Tx, companyID int64, event DecisionEvent, record int64) (status string, err error) {
	query := `SELECT status FROM mrp_work_orders WHERE id=$1 AND company_id=$2`
	if event.RecordType == "BOM" {
		query = `SELECT revision_status FROM mrp_boms WHERE id=$1 AND company_id=$2`
	}
	err = tx.QueryRow(ctx, query, record, companyID).Scan(&status)
	return status, missing(err)
}

// addEvidence adds a file, a reference, both or nothing to a step.
func addEvidence(ctx context.Context, tx pgx.Tx, companyID, userID, decisionID int64, step int, e Evidence) error {
	e.Reference = strings.TrimSpace(e.Reference)
	if utf8.RuneCountInString(e.Reference) > decisionReasonMax {
		return refuse("Rujukan paling banyak 500 huruf / The reference has at most 500 letters")
	}
	if e.Reference != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO mrp_decision_evidence(decision_id,company_id,step,reference,added_by) VALUES($1,$2,$3,$4,$5)`, decisionID, companyID, step, e.Reference, userID); err != nil {
			return err
		}
	}
	if e.FileName == "" {
		return nil
	}
	if len(e.Content) == 0 || len(e.Content) > MaxEvidence {
		return refuse("Berkas kosong, atau lebih besar dari 10 MB / The file is empty, or larger than 10 MB")
	}
	sum := sha256.Sum256(e.Content)
	_, err := tx.Exec(ctx, `INSERT INTO mrp_decision_evidence(decision_id,company_id,step,file_name,content_type,content,sha256,added_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		decisionID, companyID, step, e.FileName, http.DetectContentType(e.Content), e.Content, hex.EncodeToString(sum[:]), userID)
	return err
}

// AddEvidence adds to the step that is waiting. Whoever asked does so, or whoever may decide it.
func (s *DecisionService) AddEvidence(ctx context.Context, companyID, userID, id int64, evidence Evidence) error {
	if strings.TrimSpace(evidence.Reference) == "" && evidence.FileName == "" {
		return refuse("Pilih berkas atau tulis rujukan / Choose a file or write a reference")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		d, err := s.load(ctx, tx, companyID, id, true)
		if err != nil {
			return err
		}
		if d.AskedBy != userID || d.Status != "OPEN" {
			if err := s.mayDecide(ctx, tx, companyID, userID, d); err != nil {
				return err
			}
		}
		if err := addEvidence(ctx, tx, companyID, userID, id, d.Step, evidence); err != nil {
			return err
		}
		return recordEvent(ctx, tx, companyID, userID, d.RecordType, d.RecordID, "DECISION_EVIDENCE", map[string]any{"decision_id": id, "step": d.Step, "reference": strings.TrimSpace(evidence.Reference), "file": evidence.FileName})
	})
}

// VoteInput decides a step. Step is the one that the page showed.
type VoteInput struct {
	CompanyID, UserID, DecisionID int64
	Step                          int
	Approve                       bool
	Reason                        string
	Evidence                      Evidence
	Token                         string // the password or code of whoever decides
}

// Vote decides the step that is waiting: the next one waits then, or the decision is taken.
func (s *DecisionService) Vote(ctx context.Context, in VoteInput) (d Decision, err error) {
	in.Reason = strings.TrimSpace(in.Reason)
	switch {
	case utf8.RuneCountInString(in.Reason) > decisionReasonMax:
		return d, refuse("Alasan paling banyak 500 huruf / The reason has at most 500 letters")
	case !in.Approve && in.Reason == "":
		return d, refuse("Tulis alasan penolakannya / Write why it is refused")
	case in.Token == "":
		return d, refuse("Isi password atau kode autentikator Anda / Enter your password or authenticator code")
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The record is locked first, as by whatever waits for the decision.
		if d, err = s.load(ctx, tx, in.CompanyID, in.DecisionID, false); err != nil {
			return err
		}
		event, _ := decisionEvent(d.Event)
		snapshot, _, err := loadWithRelease(ctx, tx, in.CompanyID, event.RecordType, d.RecordID, true)
		if err != nil {
			return err
		}
		if d, err = s.load(ctx, tx, in.CompanyID, in.DecisionID, true); err != nil {
			return err
		}
		if d.Status == "OPEN" && d.Step != in.Step {
			return refuse("Langkah ini baru saja diputuskan orang lain; lihat keadaannya sekarang / Somebody else has just decided this step; look at how it stands now")
		}
		if err := s.mayDecide(ctx, tx, in.CompanyID, in.UserID, d); err != nil {
			return err
		}
		if err := addEvidence(ctx, tx, in.CompanyID, in.UserID, d.ID, d.Step, in.Evidence); err != nil {
			return err
		}
		step := d.Rule.Steps[d.Step-1]
		if in.Approve {
			if event.asItIs && snapshot.Hash != d.RecordHash {
				return refuse("Ini, resepnya, atau langkah kerjanya sudah berubah sejak diminta; tolak, agar diminta lagi / It has changed since the decision was asked for, or its recipe or steps have; refuse it, so that it is asked for again")
			}
			var proved bool
			if err := tx.QueryRow(ctx, `SELECT $3='NONE' OR EXISTS (SELECT 1 FROM mrp_decision_evidence WHERE decision_id=$1 AND step=$2 AND ($3='ANY' OR $3='FILE' AND content IS NOT NULL OR $3='REFERENCE' AND reference<>''))`, d.ID, d.Step, step.Evidence).Scan(&proved); err != nil {
				return err
			}
			if !proved {
				return refuse(map[string]string{
					EvidenceFile:      "Langkah ini memerlukan berkas sebagai bukti / This step needs a file as evidence",
					EvidenceReference: "Langkah ini memerlukan rujukan sebagai bukti / This step needs a reference as evidence",
					EvidenceAny:       "Langkah ini memerlukan berkas atau rujukan sebagai bukti / This step needs a file or a reference as evidence",
				}[step.Evidence])
			}
		}
		word, outcome := "Reject", "REFUSED"
		if in.Approve {
			word, outcome = "Approve", "APPROVED"
		}
		meaning := fmt.Sprintf("%s: %s, %d/%d %s", word, d.Rule.Name, d.Step, len(d.Rule.Steps), step.Name)
		if in.Reason != "" {
			meaning += ": " + in.Reason
		}
		signature, err := s.signer.signSnapshot(ctx, tx, snapshot, in.UserID, d.Rule.RetentionDays, meaning, "", in.Token)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mrp_decision_votes(decision_id,company_id,step,approved,reason,decided_by,signature_id) VALUES($1,$2,$3,$4,$5,$6,$7)`, d.ID, in.CompanyID, d.Step, in.Approve, in.Reason, in.UserID, signature); err != nil {
			return err
		}
		if in.Approve && d.Step < len(d.Rule.Steps) {
			_, err = tx.Exec(ctx, `UPDATE mrp_decisions SET step=step+1,step_since=NOW() WHERE id=$1 AND company_id=$2`, d.ID, in.CompanyID)
		} else {
			d.Status = outcome
			_, err = tx.Exec(ctx, `UPDATE mrp_decisions SET status=$3,closed_at=NOW() WHERE id=$1 AND company_id=$2`, d.ID, in.CompanyID, outcome)
		}
		if err != nil {
			return err
		}
		return recordEvent(ctx, tx, in.CompanyID, in.UserID, event.RecordType, d.RecordID, "DECISION_STEP_"+outcome, map[string]any{"decision_id": d.ID, "event": d.Event, "gate": d.Rule.Name, "step": d.Step, "steps": len(d.Rule.Steps), "reason": in.Reason, "status": d.Status})
	})
	return d, err
}

// Withdraw takes back what was asked for. Whoever asked does so, or somebody who manages production.
func (s *DecisionService) Withdraw(ctx context.Context, companyID, userID, id int64, manages bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		d, err := s.load(ctx, tx, companyID, id, true)
		if err != nil {
			return err
		}
		if d.Status != "OPEN" {
			return refuse("Keputusan ini sudah selesai / This decision is closed")
		}
		if d.AskedBy != userID && !manages {
			return refuse("Hanya yang meminta, atau pengelola produksi, yang menariknya kembali / Only whoever asked, or somebody who manages production, takes it back")
		}
		if _, err := tx.Exec(ctx, `UPDATE mrp_decisions SET status='WITHDRAWN',closed_at=NOW() WHERE id=$1 AND company_id=$2`, id, companyID); err != nil {
			return err
		}
		return recordEvent(ctx, tx, companyID, userID, d.RecordType, d.RecordID, "DECISION_WITHDRAWN", map[string]any{"decision_id": id, "event": d.Event, "gate": d.Rule.Name})
	})
}

// File returns the content of a file that was added as evidence.
func (s *DecisionService) File(ctx context.Context, companyID, decisionID, id int64) (e Evidence, contentType string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT file_name,content_type,content FROM mrp_decision_evidence WHERE id=$1 AND decision_id=$2 AND company_id=$3 AND content IS NOT NULL`, id, decisionID, companyID).Scan(&e.FileName, &contentType, &e.Content)
	return e, contentType, missing(err)
}

// Gate is a policy that is in force for an event, and how the decision about one record stands.
type Gate struct {
	Event, Label, Name string
	DecisionID         int64 // 0 if nobody has asked
	Status, Step       string
	Reason             string // why it was refused
	changed            bool   // the record has changed since it was approved
}

// Passed says that nothing has to be waited for.
func (g Gate) Passed() bool { return g.Status == "APPROVED" && !g.changed }

// gateOf returns nil if nothing has to be decided. hash is that of the record now.
func gateOf(ctx context.Context, tx pgx.Tx, companyID int64, event DecisionEvent, record int64, hash string) (*Gate, error) {
	g := Gate{Event: event.Code, Label: event.Label}
	var decided *string
	err := tx.QueryRow(ctx, `SELECT p.name,COALESCE(d.id,0),COALESCE(d.status,''),COALESCE(d.step,''),COALESCE(d.reason,''),d.record_hash FROM mrp_decision_policies p LEFT JOIN LATERAL (
			SELECT d.id,`+decisionStatus+` AS status,COALESCE(d.rule->'steps'->(d.step-1)->>'name','') AS step,d.record_hash,(SELECT v.reason FROM mrp_decision_votes v WHERE v.decision_id=d.id AND NOT v.approved) AS reason
			FROM mrp_decisions d WHERE d.company_id=p.company_id AND d.event=p.event AND COALESCE(d.bom_id,d.work_order_id)=$3 ORDER BY d.id DESC LIMIT 1) d ON TRUE
		WHERE p.company_id=$1 AND p.event=$2 AND p.active`, companyID, event.Code, record).Scan(&g.Name, &g.DecisionID, &g.Status, &g.Step, &g.Reason, &decided)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	g.changed = event.asItIs && decided != nil && *decided != hash
	return &g, err
}

// passGate refuses what has to be decided first. The caller holds the record, so that it stays as it is; plan is what a
// draft gets when it is released.
func passGate(ctx context.Context, tx pgx.Tx, companyID int64, code string, record int64, plan *releasePlan) error {
	event, ok := decisionEvent(code)
	if !ok {
		return fmt.Errorf("mrp: no event %q", code)
	}
	var hash string
	if event.asItIs {
		snapshot, err := loadCanonicalRecordSnapshot(ctx, tx, companyID, event.RecordType, record, false)
		if err == nil {
			snapshot, err = snapshot.releasing(plan)
		}
		if err != nil {
			return err
		}
		hash = snapshot.Hash
	}
	gate, err := gateOf(ctx, tx, companyID, event, record, hash)
	if err != nil || gate == nil || gate.Passed() {
		return err
	}
	name := gate.Name
	switch gate.Status {
	case "OPEN":
		return refuse(fmt.Sprintf("Keputusan %s masih ditunggu: %s / The decision %s is still waiting: %s", name, gate.Step, name, gate.Step))
	case "REFUSED":
		reason := plain(gate.Reason)
		return refuse(fmt.Sprintf("Keputusan %s ditolak: %s. Perbaiki, lalu minta lagi. / The decision %s was refused: %s. Put it right, and ask again.", name, reason, name, reason))
	case "APPROVED":
		return refuse(fmt.Sprintf("Ini, resepnya, atau langkah kerjanya sudah berubah sejak keputusan %s; minta lagi / It has changed since the decision %s, or its recipe or steps have; ask for it again", name, name))
	}
	return refuse(fmt.Sprintf("Ini memerlukan keputusan %s; mintalah dulu / This needs the decision %s; ask for it first", name, name))
}

// Gates returns what a record waits for or could wait for as it is now.
func (s *DecisionService) Gates(ctx context.Context, companyID int64, recordType string, record int64) (gates []Gate, err error) {
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		hash := ""
		for _, event := range DecisionEvents {
			if event.RecordType != recordType {
				continue
			}
			status, err := recordStatus(ctx, tx, companyID, event, record)
			if err != nil {
				return err
			}
			if !slices.Contains(event.states, status) {
				continue
			}
			if event.asItIs && hash == "" {
				snapshot, _, err := loadWithRelease(ctx, tx, companyID, recordType, record, false)
				if err != nil {
					return err
				}
				hash = snapshot.Hash
			}
			gate, err := gateOf(ctx, tx, companyID, event, record, hash)
			if err != nil {
				return err
			}
			if gate != nil {
				gates = append(gates, *gate)
			}
		}
		return nil
	})
	return gates, err
}

// endDecisions takes back what was asked for about a record and cannot happen to it any more in the state that it has now:
// a draft that was cancelled is not released. Nobody has to decide about it.
func endDecisions(ctx context.Context, tx pgx.Tx, companyID, actorID int64, recordType string, record int64, status string) error {
	over := []string{}
	for _, event := range DecisionEvents {
		if event.RecordType == recordType && !slices.Contains(event.states, status) {
			over = append(over, event.Code)
		}
	}
	_, err := tx.Exec(ctx, `WITH ended AS (UPDATE mrp_decisions SET status='WITHDRAWN',closed_at=NOW() WHERE company_id=$1 AND event=ANY($2) AND COALESCE(bom_id,work_order_id)=$3 AND status='OPEN' RETURNING *)
		INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id,detail)
		SELECT company_id,$4,$3,'DECISION_WITHDRAWN',$5::bigint,jsonb_build_object('decision_id',id,'event',event,'gate',rule->>'name','step',step,'because',$6::text) FROM ended`, companyID, over, record, recordType, actorID, status)
	return err
}

// lapse closes decisions that nobody took in time: about one record, or all of them with a company of 0.
func (s *DecisionService) lapse(ctx context.Context, tx pgx.Tx, actorID, companyID, record int64) error {
	_, err := tx.Exec(ctx, `WITH late AS (UPDATE mrp_decisions d SET status='LAPSED',closed_at=NOW() WHERE d.status='OPEN' AND `+decisionStatus+`='LAPSED' AND ($2::bigint=0 OR d.company_id=$2 AND COALESCE(d.bom_id,d.work_order_id)=$3) RETURNING d.*)
		INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id,detail)
		SELECT company_id,CASE WHEN bom_id IS NULL THEN 'WORK_ORDER' ELSE 'BOM' END,COALESCE(bom_id,work_order_id),'DECISION_LAPSED',$1::bigint,jsonb_build_object('decision_id',id,'event',event,'gate',rule->>'name','step',step) FROM late`, actorID, companyID, record)
	return err
}

// Tidy closes what has lapsed, and removes decisions with their evidence that are older than their policy keeps them
// (mrp_decision_expired). Signatures and the audit log stay. It returns how many decisions are gone.
func (s *DecisionService) Tidy(ctx context.Context, actorID int64) (removed int64, err error) {
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.lapse(ctx, tx, actorID, 0, 0) }); err != nil {
		return 0, err
	}
	for {
		gone, err := s.pool.Exec(ctx, `WITH gone AS (DELETE FROM mrp_decisions WHERE id IN (SELECT d.id FROM mrp_decisions d WHERE mrp_decision_expired(d) AND company_uses(d.company_id,'mrp') ORDER BY d.id LIMIT 200) RETURNING *)
			INSERT INTO mrp_audit_events(company_id,record_type,record_id,event_type,actor_id,detail)
			SELECT company_id,CASE WHEN bom_id IS NULL THEN 'WORK_ORDER' ELSE 'BOM' END,COALESCE(bom_id,work_order_id),'DECISION_REMOVED',$1::bigint,
				jsonb_build_object('decision_id',id,'event',event,'gate',rule->>'name','status',status,'closed_at',closed_at,'evidence',(SELECT COUNT(*) FROM mrp_decision_evidence e WHERE e.decision_id=gone.id)) FROM gone`, actorID)
		if err != nil || gone.RowsAffected() == 0 {
			return removed, err
		}
		removed += gone.RowsAffected()
	}
}

// holders counts the people of a company who have one of the roles.
func (s *ComplianceService) holders(ctx context.Context, companyID int64, roles []string) (n int, err error) {
	err = s.pool.QueryRow(ctx, `SELECT COUNT(DISTINCT u.id) FROM users u JOIN roles r ON r.name=ANY($2) WHERE u.is_active
		AND (NOT $3::boolean AND EXISTS (SELECT 1 FROM user_roles x WHERE x.user_id=u.id AND x.role_id=r.id)
		OR $3::boolean AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.role_id=r.id AND a.company_id=$1 AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())))`, companyID, roles, s.rolesInCompany).Scan(&n)
	return n, err
}
