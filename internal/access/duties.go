package access

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Conflict is two duties that check each other. Whoever holds a right of each side in a company holds both.
type Conflict struct {
	Key        string
	One, Other []string
	Text       string
}

// Conflicts are the combinations that need a reason. What a single document needs, such as a payment that is not
// approved by whoever proposed it, is refused by its module whatever anybody accepts here.
var Conflicts = []Conflict{
	{"pay-propose-approve", []string{"finance.payment.propose"}, []string{"finance.payment.approve"}, "Mengusulkan dan menyetujui pembayaran / Proposes and approves payments"},
	{"pay-approve-execute", []string{"finance.payment.approve"}, []string{"finance.payment.execute"}, "Menyetujui dan melaksanakan pembayaran / Approves and executes payments"},
	{"pay-reconcile", []string{"finance.payment.execute", "finance.ap.payment", "finance.ap.advance"}, []string{"finance.bank_feed.manage"}, "Melaksanakan pembayaran dan mencocokkan rekening bank / Executes payments and reconciles the bank"},
	{"supplier-pay", []string{"master.edit"}, []string{"finance.payment.approve", "finance.payment.execute", "finance.ap.payment", "finance.ap.advance"}, "Mengubah data pemasok dan membayarnya / Changes suppliers and pays them"},
	{"supplier-bill", []string{"master.edit"}, []string{"finance.ap.create", "finance.ap.post"}, "Mengubah data pemasok dan mencatat tagihannya / Changes suppliers and enters their invoices"},
	{"bill-pay", []string{"finance.ap.create", "finance.ap.edit", "finance.ap.post"}, []string{"finance.payment.approve", "finance.payment.execute", "finance.ap.payment", "finance.ap.advance"}, "Mencatat tagihan pemasok dan menyetujui pembayarannya / Enters supplier invoices and releases their payment"},
	{"order-receive", []string{"procurement.edit"}, []string{"procurement.receive"}, "Memesan barang dan mencatat penerimaannya / Orders goods and records their receipt"},
	{"order-bill", []string{"procurement.edit"}, []string{"finance.ap.post"}, "Memesan barang dan membukukan tagihannya / Orders goods and posts their invoices"},
	{"receive-bill", []string{"procurement.receive"}, []string{"finance.ap.post"}, "Mencatat penerimaan barang dan membukukan tagihannya / Records receipts of goods and posts their invoices"},
	{"order-variance", []string{"procurement.edit"}, []string{"procurement.variance.approve"}, "Memesan barang dan menerima selisih harganya / Orders goods and accepts differences of price"},
	{"contract-approve", []string{"procurement.contract.create", "procurement.contract.manage"}, []string{"procurement.contract.approve"}, "Menulis dan menyetujui kontrak pemasok / Writes and approves supplier contracts"},
	{"rfq-award", []string{"procurement.rfq.manage"}, []string{"procurement.rfq.award"}, "Mencatat penawaran dan memilih pemenangnya / Enters offers and awards them"},
	{"journal-lock", []string{"finance.gl.edit"}, []string{"finance.override.lock"}, "Membuat jurnal dan melewati kunci periode / Writes journals and overrides the lock of a period"},
	{"sales-credit", []string{"sales.order.create", "sales.order.edit"}, []string{"sales.order.credit", "sales.customer.edit"}, "Menjual dan menentukan batas kredit / Sells and decides about credit limits"},
	{"quote-approve", []string{"sales.quotation.create", "sales.quotation.edit"}, []string{"sales.quotation.approve"}, "Menulis dan menyetujui penawaran / Writes and approves quotations"},
	{"receivable-credit", []string{"sales.order.create", "sales.order.edit"}, []string{"finance.ar.credit_note.post", "finance.ar.edit"}, "Menjual dan mengubah piutang / Sells and changes receivables"},
	{"receipt-credit", []string{"finance.ar.edit"}, []string{"finance.ar.credit_note.post"}, "Mencatat pembayaran pelanggan dan membukukan nota kredit / Records payments of customers and posts credit notes"},
	{"payroll-pay", []string{"payroll.process", "hr.compensation.admin"}, []string{"payroll.post"}, "Menghitung gaji dan membayarnya / Prepares payroll and pays it"},
	{"expense-pay", []string{"hr.expense.admin"}, []string{"hr.expense.pay"}, "Mengelola klaim biaya dan membayarnya / Administers expense claims and pays them"},
	{"transfer-approve", []string{"distribution.transfers.create"}, []string{"distribution.transfers.approve", "distribution.transfers.close"}, "Membuat dan menyetujui transfer barang / Creates and approves transfers of goods"},
	{"production-quality", []string{"mrp.manage"}, []string{"mrp.quality.approve", "qms.hold.manage", "qms.goods.decide"}, "Mengatur produksi dan melepas barang yang ditahan / Runs production and releases goods on hold"},
	{"inspect-decide", []string{"qms.inspection.execute"}, []string{"qms.goods.decide"}, "Memeriksa barang dan memutuskan barang yang gagal / Inspects goods and decides about those that fail"},
	{"capa-verify", []string{"qms.capa.manage"}, []string{"qms.capa.verify"}, "Menjalankan dan memverifikasi tindakan korektif / Carries out and verifies corrective actions"},
	{"maintenance-cost", []string{"cmms.work_order.execute"}, []string{"cmms.cost.approve"}, "Mengerjakan pemeliharaan dan menyetujui biayanya / Does maintenance and approves its cost"},
	{"access-money", []string{"permissions.assign"}, []string{"finance.payment.approve", "finance.payment.execute", "finance.ap.payment", "finance.ap.advance", "payroll.post"}, "Memberi peran dan mengeluarkan uang / Gives roles and releases money"},
}

// combined are the conflicts within a set of rights.
func combined(rights []string) (found []Conflict) {
	for _, c := range Conflicts {
		if slices.ContainsFunc(c.One, func(p string) bool { return slices.Contains(rights, p) }) && slices.ContainsFunc(c.Other, func(p string) bool { return slices.Contains(rights, p) }) {
			found = append(found, c)
		}
	}
	return found
}

// DutiesError says which combinations a role would make, that nobody has given a reason for.
type DutiesError struct{ Conflicts []Conflict }

func (e *DutiesError) Error() string { return ErrDuties.Error() }

// Unwrap makes it an ErrDuties.
func (e *DutiesError) Unwrap() error { return ErrDuties }

// Message is what the person reads who gives the role.
func (e *DutiesError) Message() string {
	id, en := make([]string, len(e.Conflicts)), make([]string, len(e.Conflicts))
	for i, c := range e.Conflicts {
		id[i], en[i], _ = strings.Cut(c.Text, " / ")
	}
	return "Peran ini membuat orang itu memegang tugas yang saling mengawasi; berikan alasan: " + strings.Join(id, "; ") +
		" / With this role the person holds duties that check each other; give a reason: " + strings.Join(en, "; ")
}

// Combination is somebody who holds both sides of a conflict in the company.
type Combination struct {
	UserID     int64
	Person     string // email
	Name       string
	Conflict   Conflict
	Roles      string // that bring it
	Reason, By string // if somebody accepted it
	AcceptedAt *time.Time
	brings     []int64 // the assignments of these roles
}

// Seen names the combination as somebody saw it: the conflict, and the roles that brought it.
func (c Combination) Seen() string { return c.Conflict.Key + " " + fmt.Sprint(c.brings) }

// PersonDuties is what one person holds of them.
type PersonDuties struct {
	UserID int64
	Person string
	Own    bool // the actor's: somebody else has to look
	Open   int  // without a reason
	Held   []Combination
}

// combinations reads who holds duties that check each other in a company, now or with a role that begins later: one
// person, or with 0 everybody with an open account.
func combinations(ctx context.Context, db querier, companyID, userID int64) (all []Combination, err error) {
	var watched []string
	for _, c := range Conflicts {
		watched = append(append(watched, c.One...), c.Other...)
	}
	rows, err := db.Query(ctx, `SELECT u.id,u.email,u.name,r.name,h.assignments,ARRAY(SELECT p.name FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id WHERE rp.role_id=r.id AND p.name=ANY($3))
		FROM (SELECT a.user_id,a.role_id,ARRAY_AGG(a.id ORDER BY a.id) AS assignments FROM rbac_user_role_assignments a WHERE a.company_id=$1 AND a.branch_id IS NULL AND `+lasting+` AND ($2::bigint=0 OR a.user_id=$2) GROUP BY 1,2) h
			JOIN users u ON u.id=h.user_id JOIN roles r ON r.id=h.role_id
		WHERE u.is_active OR $2::bigint>0 ORDER BY LOWER(u.name),u.email,u.id,r.name`, companyID, userID, watched)
	if err != nil {
		return nil, err
	}
	type held struct {
		UserID            int64
		Email, Name, Role string
		Assignments       []int64
		Rights            []string
	}
	roles, err := pgx.CollectRows(rows, pgx.RowToStructByPos[held])
	if err != nil {
		return nil, err
	}
	rows, err = db.Query(ctx, `SELECT x.user_id,x.conflict,x.reason,b.email,x.accepted_at,x.assignments FROM duty_exceptions x JOIN users b ON b.id=x.accepted_by WHERE x.company_id=$1 AND ($2::bigint=0 OR x.user_id=$2)`, companyID, userID)
	if err != nil {
		return nil, err
	}
	type exception struct {
		UserID               int64
		Conflict, Reason, By string
		At                   time.Time
		Assignments          []int64
	}
	accepted, err := pgx.CollectRows(rows, pgx.RowToStructByPos[exception])
	if err != nil {
		return nil, err
	}
	for len(roles) > 0 {
		who := roles[0]
		n := slices.IndexFunc(roles, func(h held) bool { return h.UserID != who.UserID })
		if n < 0 {
			n = len(roles)
		}
		var rights []string
		for _, role := range roles[:n] {
			rights = append(rights, role.Rights...)
		}
		for _, c := range combined(rights) {
			found := Combination{UserID: who.UserID, Person: who.Email, Name: who.Name, Conflict: c}
			var via []string
			for _, role := range roles[:n] {
				if slices.ContainsFunc(role.Rights, func(p string) bool { return slices.Contains(c.One, p) || slices.Contains(c.Other, p) }) {
					via, found.brings = append(via, role.Role), append(found.brings, role.Assignments...)
				}
			}
			found.Roles = strings.Join(via, ", ")
			slices.Sort(found.brings)
			for _, x := range accepted {
				// A reason is about exactly the roles that brought the pair then. What is left of them may bring it for another.
				if x.UserID == who.UserID && x.Conflict == c.Key && slices.Equal(found.brings, x.Assignments) {
					found.Reason, found.By, found.AcceptedAt = x.Reason, x.By, &x.At
				}
			}
			all = append(all, found)
		}
		roles = roles[n:]
	}
	return all, nil
}

// giveDuties lets a role in, given by do, if it brings no conflict, by itself or with others, or there is a reason.
func (s *Service) giveDuties(ctx context.Context, tx pgx.Tx, actor Actor, userID int64, reason string, do func() error) error {
	if !s.rolesInCompany { // v0.10-core keeps what it was released with
		return do()
	}
	before, err := combinations(ctx, tx, actor.CompanyID, userID)
	if err != nil {
		return err
	}
	if err := do(); err != nil {
		return err
	}
	after, err := combinations(ctx, tx, actor.CompanyID, userID)
	if err != nil {
		return err
	}
	fresh := slices.DeleteFunc(after, func(c Combination) bool {
		return slices.ContainsFunc(before, func(b Combination) bool { return b.Seen() == c.Seen() })
	})
	if len(fresh) == 0 {
		return nil
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		refused := &DutiesError{}
		for _, c := range fresh {
			refused.Conflicts = append(refused.Conflicts, c.Conflict)
		}
		return refused
	}
	return s.accept(ctx, tx, actor, userID, reason, fresh...)
}

// NewDuties is giveDuties for an account that has just been created with a role.
func (s *Service) NewDuties(ctx context.Context, tx pgx.Tx, actorID, companyID, userID int64, reason string, do func() error) error {
	return s.giveDuties(ctx, tx, Actor{UserID: actorID, CompanyID: companyID}, userID, reason, do)
}

func (s *Service) accept(ctx context.Context, tx pgx.Tx, actor Actor, userID int64, reason string, held ...Combination) error {
	if len([]rune(reason)) > 500 {
		return ErrInvalid
	}
	keys := make([]string, len(held))
	for i, c := range held {
		keys[i] = c.Conflict.Key
		if _, err := tx.Exec(ctx, `INSERT INTO duty_exceptions(company_id,user_id,conflict,reason,accepted_by,assignments) VALUES($1,$2,$3,$4,$5,$6)
			ON CONFLICT (company_id,user_id,conflict) DO UPDATE SET reason=EXCLUDED.reason,accepted_by=EXCLUDED.accepted_by,assignments=EXCLUDED.assignments,accepted_at=NOW()`, actor.CompanyID, userID, keys[i], reason, actor.UserID, c.brings); err != nil {
			return err
		}
	}
	return s.record(ctx, tx, actor, "duties.accepted", "user", userID, map[string]any{"conflicts": keys, "reason": reason})
}

// forgetReasons drops the reasons for pairs that a change of a role has ended, so that they need another one if they
// come back. Those of closed accounts go as well: whoever opens one again looks at it anew.
func forgetReasons(ctx context.Context, tx pgx.Tx, companies []int64) error {
	for _, company := range companies {
		held, err := combinations(ctx, tx, company, 0)
		if err != nil {
			return err
		}
		var users []int64
		var keys []string
		for _, c := range held {
			users, keys = append(users, c.UserID), append(keys, c.Conflict.Key)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM duty_exceptions x WHERE x.company_id=$1 AND NOT EXISTS (SELECT 1 FROM UNNEST($2::bigint[],$3::text[]) h(user_id,conflict) WHERE h.user_id=x.user_id AND h.conflict=x.conflict)`, company, users, keys); err != nil {
			return err
		}
	}
	return nil
}

// Duties is the page of conflicts of duties in the company.
type Duties struct {
	People []PersonDuties
	Open   int // people with something that nobody has given a reason for
	Roles  []RoleDuties
}

// RoleDuties is a role that combines duties by itself.
type RoleDuties struct {
	ID        int64
	Name      string
	Conflicts []Conflict
}

// Duties lists who holds duties that check each other in the company, and which roles bring that by themselves.
func (s *Service) Duties(ctx context.Context, actor Actor) (page Duties, err error) {
	all, err := combinations(ctx, s.pool, actor.CompanyID, 0)
	if err != nil {
		return page, err
	}
	for _, c := range all {
		if n := len(page.People); n == 0 || page.People[n-1].UserID != c.UserID {
			page.People = append(page.People, PersonDuties{UserID: c.UserID, Person: c.Person, Own: c.UserID == actor.UserID})
		}
		last := &page.People[len(page.People)-1]
		last.Held = append(last.Held, c)
		if c.AcceptedAt == nil {
			if last.Open++; last.Open == 1 {
				page.Open++
			}
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.name,ARRAY_AGG(p.name) FROM roles r JOIN role_permissions rp ON rp.role_id=r.id JOIN permissions p ON p.id=rp.permission_id
		WHERE EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.role_id=r.id AND a.company_id=$1 AND `+lasting+`) GROUP BY r.id,r.name ORDER BY r.name,r.id`, actor.CompanyID)
	if err != nil {
		return page, err
	}
	roles, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID     int64
		Name   string
		Rights []string
	}])
	for _, role := range roles {
		if found := combined(role.Rights); len(found) > 0 {
			page.Roles = append(page.Roles, RoleDuties{ID: role.ID, Name: role.Name, Conflicts: found})
		}
	}
	return page, err
}

// Accept gives the reason for the combinations that somebody else holds and that have none yet. seen are those that the
// page showed: a reason is not about what has come since.
func (s *Service) Accept(ctx context.Context, actor Actor, userID int64, seen []string, reason string) error {
	return s.duty(ctx, actor, userID, func(tx pgx.Tx, held []Combination) error {
		if reason = strings.TrimSpace(reason); reason == "" {
			return ErrInvalid
		}
		open := slices.DeleteFunc(held, func(c Combination) bool { return c.AcceptedAt != nil || !slices.Contains(seen, c.Seen()) })
		if len(open) == 0 {
			return shared.ErrChangedMeanwhile
		}
		return s.accept(ctx, tx, actor, userID, reason, open...)
	})
}

// Refuse takes the reason for a combination back, so that it is open again.
func (s *Service) Refuse(ctx context.Context, actor Actor, userID int64, conflict string) error {
	return s.duty(ctx, actor, userID, func(tx pgx.Tx, held []Combination) error {
		i := slices.IndexFunc(held, func(c Combination) bool { return c.Conflict.Key == conflict && c.AcceptedAt != nil })
		if i < 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM duty_exceptions WHERE company_id=$1 AND user_id=$2 AND conflict=$3`, actor.CompanyID, userID, conflict); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "duties.reopened", "user", userID, map[string]any{"conflicts": []string{conflict}, "reason": held[i].Reason})
	})
}

func (s *Service) duty(ctx context.Context, actor Actor, userID int64, do func(pgx.Tx, []Combination) error) error {
	return s.begin(ctx, actor, shared.PermPermissionsReview, func(tx pgx.Tx) error {
		if userID == actor.UserID {
			return ErrOwn
		}
		if userID <= 0 {
			return ErrNotFound
		}
		held, err := combinations(ctx, tx, actor.CompanyID, userID)
		if err != nil {
			return err
		}
		return do(tx, held)
	})
}
