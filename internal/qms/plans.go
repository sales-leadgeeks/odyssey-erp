package qms

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Plans for inspections. A plan is about a product or a category, on one occasion. What it asks for is in its versions,
// which never change: an inspection keeps the one that it was made by.

// Occasions on which a plan asks for an inspection.
const (
	OnReceipt    = "RECEIPT"
	OnProduction = "PRODUCTION" // after a step, or without one when finished goods go into stock
	OnStock      = "STOCK"      // when somebody plans one
)

// Occasions are those that somebody chooses from.
var Occasions = []string{OnReceipt, OnProduction, OnStock}

// What a company does with goods that a plan asks an inspection for.
const (
	RuleOff  = "OFF"  // no inspection is made by itself
	RuleWarn = "WARN" // it is made, and the goods can go
	RuleHold = "HOLD" // they stay until it has passed
)

// Rules are those that somebody chooses from.
var Rules = []string{RuleHold, RuleWarn, RuleOff}

// How much of the goods is looked at.
const (
	SampleAll     = "ALL"
	SampleCount   = "COUNT"
	SamplePercent = "PERCENT"
)

// Kinds of criteria.
const (
	ByMeasure  = "MEASURE"
	ByQuestion = "YES_NO"
)

const (
	maxCriteria = 100
	planUnique  = "qms_inspection_plans_in_use"
)

// By is who does something, and for which company.
type By struct{ CompanyID, UserID int64 }

// Criterion is something to measure, or a question that has to be answered with yes. Limits are decimals; one can be empty.
type Criterion struct {
	ID                                     int64
	Name, Instructions, Kind, Lower, Upper string
	Unit                                   string
	Optional                               bool
}

// Expected says what a criterion wants, for people.
func (c Criterion) Expected() string {
	switch {
	case c.Kind != ByMeasure:
		return "Ya / Yes"
	case c.Lower == "":
		return strings.TrimSpace("≤ " + c.Upper + " " + c.Unit)
	case c.Upper == "":
		return strings.TrimSpace("≥ " + c.Lower + " " + c.Unit)
	}
	return strings.TrimSpace(c.Lower + " – " + c.Upper + " " + c.Unit)
}

// PlanInput is a plan as somebody writes it.
type PlanInput struct {
	Name, Description        string
	ProductID, CategoryID    int64
	Occasion                 string
	Step                     int32
	SampleKind, SampleNumber string
	Criteria                 []Criterion
}

// PlanVersion is a plan with what one version of it asks for.
type PlanVersion struct {
	sqlc.ListInspectionPlansRow
	Criteria []Criterion
}

func refuse(text string) error { return shared.NewValidationError("", text) }

// check completes and validates what can be said without the database.
func (in *PlanInput) check() error {
	in.Name, in.Description = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description)
	switch {
	case in.Name == "" || utf8.RuneCountInString(in.Name) > 100:
		return refuse("Beri rencana ini nama, paling banyak 100 huruf / Give this plan a name, at most 100 letters")
	case utf8.RuneCountInString(in.Description) > 1000:
		return refuse("Keterangannya terlalu panjang / The description is too long")
	case (in.ProductID == 0) == (in.CategoryID == 0):
		return refuse("Pilih sebuah produk atau sebuah kategori / Choose a product or a category")
	case !slices.Contains(Occasions, in.Occasion):
		return refuse("Pilih kapan barang diperiksa / Choose when the goods are inspected")
	case in.Step < 0 || in.Step > 0 && (in.Occasion != OnProduction || in.ProductID == 0):
		return refuse("Nomor langkah hanya untuk produksi sebuah produk / The number of a step is for the production of a product only")
	case len(in.Criteria) == 0 || len(in.Criteria) > maxCriteria:
		return refuse("Tulis satu sampai 100 kriteria / Write one to 100 criteria")
	case !slices.ContainsFunc(in.Criteria, func(c Criterion) bool { return !c.Optional }):
		return refuse("Paling sedikit satu kriteria harus wajib / At least one criterion has to be required")
	}
	if in.SampleKind == SampleAll {
		in.SampleNumber = ""
	} else {
		text, err := shared.ParseAmountText(in.SampleNumber)
		number := fx.Decimal{}
		if err == nil {
			number, err = fx.ParseDecimal(text)
		}
		most := fx.MustDecimal("9999999999")
		if in.SampleKind == SamplePercent {
			most = fx.MustDecimal("100")
		}
		if in.SampleKind != SampleCount && in.SampleKind != SamplePercent || err != nil || number.Cmp(fx.MustDecimal("0.0001")) < 0 || number.Cmp(most) > 0 {
			return refuse("Isi berapa banyak yang diperiksa: semuanya, sejumlah, atau sampai 100 persen / Enter how much is looked at: everything, a number, or up to 100 per cent")
		}
		in.SampleNumber = number.Round(4).String()
	}
	for i := range in.Criteria {
		if err := in.Criteria[i].check(); err != nil {
			indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
			return refuse(fmt.Sprintf("Kriteria %d: %s / Criterion %d: %s", i+1, indonesian, i+1, english))
		}
	}
	return nil
}

func (c *Criterion) check() error {
	c.Name, c.Unit, c.Instructions = strings.TrimSpace(c.Name), strings.TrimSpace(c.Unit), strings.TrimSpace(c.Instructions)
	if c.Name == "" || utf8.RuneCountInString(c.Name) > 100 || utf8.RuneCountInString(c.Unit) > 30 || utf8.RuneCountInString(c.Instructions) > 500 {
		return refuse("tulis namanya, dan jangan terlalu panjang / write its name, and nothing too long")
	}
	if c.Kind == ByQuestion {
		if c.Lower != "" || c.Upper != "" {
			return refuse("batas hanya untuk yang diukur / limits are for what is measured only")
		}
		c.Unit = ""
		return nil
	}
	if c.Kind != ByMeasure || c.Lower == "" && c.Upper == "" {
		return refuse("isi batas bawah atau batas atas / enter a lower or an upper limit")
	}
	var limits [2]fx.Decimal
	for i, text := range []*string{&c.Lower, &c.Upper} {
		if *text == "" {
			continue
		}
		plain, err := shared.ParseAmountText(*text)
		if err != nil {
			return err
		}
		if limits[i], err = fx.ParseDecimal(plain); err != nil {
			return err
		}
		if limits[i].Cmp(fx.MustDecimal("999999999999")) > 0 || limits[i].Cmp(fx.MustDecimal("-999999999999")) < 0 || limits[i].Round(6).Cmp(limits[i]) != 0 {
			return refuse("batasnya paling banyak dua belas angka di depan dan enam di belakang titik / a limit has at most twelve digits before the point and six after it")
		}
	}
	if c.Lower != "" && c.Upper != "" && limits[0].Cmp(limits[1]) > 0 {
		return refuse("batas bawah di atas batas atas / the lower limit is above the upper one")
	}
	return nil
}

// InspectionRule is what the company does with goods that a plan asks an inspection for.
func (s *Service) InspectionRule(ctx context.Context, companyID int64) (string, error) {
	return s.repo.queries.InspectionRule(ctx, companyID)
}

// SetInspectionRule changes that, for goods that come from now on.
func (s *Service) SetInspectionRule(ctx context.Context, by By, rule string) error {
	if !slices.Contains(Rules, rule) {
		return refuse("Pilih salah satu aturan / Choose one of the rules")
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		before, err := q.InspectionRule(ctx, by.CompanyID)
		if err != nil || before == rule {
			return err
		}
		if err := q.SetInspectionRule(ctx, sqlc.SetInspectionRuleParams{CompanyID: by.CompanyID, Rule: rule, ActorID: by.UserID}); err != nil {
			return err
		}
		return s.recordTx(ctx, tx, by.UserID, AuditEntityInspectionPlan, "rule", by.CompanyID, map[string]any{"company_id": by.CompanyID, "from": before, "to": rule})
	})
}

// Plans lists the plans of a company, those in use first.
func (s *Service) Plans(ctx context.Context, companyID int64) ([]sqlc.ListInspectionPlansRow, error) {
	return s.repo.queries.ListInspectionPlans(ctx, sqlc.ListInspectionPlansParams{CompanyID: companyID})
}

// Plan is a plan as it counts now.
func (s *Service) Plan(ctx context.Context, companyID, id int64) (PlanVersion, error) {
	rows, err := s.repo.queries.ListInspectionPlans(ctx, sqlc.ListInspectionPlansParams{CompanyID: companyID, ID: id})
	if err != nil {
		return PlanVersion{}, err
	}
	if id <= 0 || len(rows) == 0 {
		return PlanVersion{}, ErrInspectionPlanNotFound
	}
	criteria, err := s.repo.criteria(ctx, companyID, id, rows[0].Version)
	return PlanVersion{ListInspectionPlansRow: rows[0], Criteria: criteria}, err
}

// PlanHistory lists the versions of a plan, the latest first.
func (s *Service) PlanHistory(ctx context.Context, companyID, id int64) ([]sqlc.PlanVersionsRow, error) {
	return s.repo.queries.PlanVersions(ctx, sqlc.PlanVersionsParams{CompanyID: companyID, PlanID: id})
}

// Categories are those that a plan can be about.
func (s *Service) Categories(ctx context.Context, companyID int64) ([]sqlc.ListCategoriesOfCompanyRow, error) {
	return s.repo.queries.ListCategoriesOfCompany(ctx, companyID)
}

func (r *Repository) criteria(ctx context.Context, companyID, planID int64, version int32) ([]Criterion, error) {
	rows, err := r.queries.PlanCriteria(ctx, sqlc.PlanCriteriaParams{CompanyID: companyID, PlanID: planID, Version: version})
	if err != nil {
		return nil, err
	}
	criteria := make([]Criterion, len(rows))
	for i, row := range rows {
		criteria[i] = Criterion{ID: row.ID, Name: row.Name, Instructions: row.Instructions, Kind: row.Kind, Lower: row.LowerLimit, Upper: row.UpperLimit, Unit: row.Unit, Optional: !row.IsRequired}
	}
	return criteria, nil
}

// SavePlan writes a new plan, or the next version of one. A plan that nobody could use before is in use afterwards.
func (s *Service) SavePlan(ctx context.Context, by By, id int64, in PlanInput) (int64, error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := errors.Join(shared.StillAsSeen(ctx), shared.FirstTime(ctx, tx)); err != nil {
			return err
		}
		q := sqlc.New(tx)
		if err := s.planCanBe(ctx, &Repository{pool: s.repo.pool, queries: q, tx: tx}, by.CompanyID, in); err != nil {
			return err
		}
		var err error
		action := "update"
		if id == 0 {
			action = "create"
			if id, err = q.AddInspectionPlan(ctx, sqlc.AddInspectionPlanParams{CompanyID: by.CompanyID, Name: in.Name, ActorID: by.UserID}); err != nil {
				return err
			}
		}
		plan, err := q.LockInspectionPlan(ctx, sqlc.LockInspectionPlanParams{ID: id, CompanyID: by.CompanyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInspectionPlanNotFound
		}
		if err != nil {
			return err
		}
		version := plan.Version + 1
		if err := q.AddPlanVersion(ctx, sqlc.AddPlanVersionParams{CompanyID: by.CompanyID, PlanID: id, Version: version, SampleKind: in.SampleKind, SampleNumber: in.SampleNumber, ActorID: by.UserID}); err != nil {
			return err
		}
		for i, c := range in.Criteria {
			if err := q.AddPlanCriterion(ctx, sqlc.AddPlanCriterionParams{CompanyID: by.CompanyID, PlanID: id, Version: version, StepSequence: int32(i + 1), Name: c.Name, Instructions: c.Instructions, // #nosec G115 -- at most maxCriteria
				IsRequired: !c.Optional, Kind: c.Kind, LowerLimit: c.Lower, UpperLimit: c.Upper, Unit: c.Unit}); err != nil {
				return err
			}
		}
		if err := q.UseInspectionPlan(ctx, sqlc.UseInspectionPlanParams{ID: id, CompanyID: by.CompanyID, Name: in.Name, Description: in.Description, ProductID: in.ProductID, CategoryID: in.CategoryID,
			Occasion: in.Occasion, Step: in.Step, Version: version, IsActive: plan.IsActive || !plan.Complete}); err != nil {
			return sameGoods(err)
		}
		return s.recordTx(ctx, tx, by.UserID, AuditEntityInspectionPlan, action, id, map[string]any{"company_id": by.CompanyID, "version": version, "occasion": in.Occasion, "criteria": len(in.Criteria)})
	})
	return id, err
}

// planCanBe checks what a plan names. The addresses and forms have been checked for the company; a step is a number.
func (s *Service) planCanBe(ctx context.Context, r *Repository, companyID int64, in PlanInput) error {
	if in.CategoryID != 0 {
		known, err := r.queries.CategoryVisibleToCompany(ctx, sqlc.CategoryVisibleToCompanyParams{ID: in.CategoryID, CompanyID: companyID})
		if err == nil && !known {
			err = refuse("Kategori itu tidak ada / There is no such category")
		}
		return err
	}
	known, err := r.ProductVisibleToCompany(ctx, in.ProductID, companyID)
	if err != nil {
		return err
	}
	if !known {
		return ErrProductNotFound
	}
	if in.Step == 0 {
		return nil
	}
	steps, err := r.queries.StepsOfProduct(ctx, sqlc.StepsOfProductParams{CompanyID: companyID, ProductID: in.ProductID})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(steps, func(step sqlc.StepsOfProductRow) bool { return step.Sequence == in.Step }) {
		return nil
	}
	if len(steps) == 0 {
		return refuse("Produk ini belum punya langkah kerja; kosongkan nomornya untuk barang jadi / This product has no steps yet; leave the number empty for finished goods")
	}
	names := make([]string, len(steps))
	for i, step := range steps { // a name must not look like the mark between two languages
		names[i] = fmt.Sprintf("%d (%s)", step.Sequence, strings.ReplaceAll(step.Name, " / ", "/"))
	}
	list := strings.Join(names, ", ")
	return refuse("Langkah produk ini: " + list + " / The steps of this product: " + list)
}

// sameGoods explains that another plan is in use for the same.
func sameGoods(err error) error {
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.ConstraintName == planUnique {
		return refuse("Sudah ada rencana yang dipakai untuk barang dan saat yang sama; ubah atau hentikan yang itu dulu / There is a plan in use for the same goods and occasion; change that one, or stop using it first")
	}
	return err
}

// SwitchPlan takes a plan into use, or out of it. Inspections that it asked for before stay.
func (s *Service) SwitchPlan(ctx context.Context, by By, id int64, use bool) error {
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		plan, err := q.LockInspectionPlan(ctx, sqlc.LockInspectionPlanParams{ID: id, CompanyID: by.CompanyID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrInspectionPlanNotFound
		case err != nil:
			return err
		case use && !plan.Complete:
			return refuse("Lengkapi rencana ini dulu: barang, saat, dan kriterianya / Complete this plan first: its goods, the occasion and the criteria")
		case plan.IsActive == use:
			return nil
		}
		if err := q.SwitchInspectionPlan(ctx, sqlc.SwitchInspectionPlanParams{ID: id, CompanyID: by.CompanyID, IsActive: use}); err != nil {
			return sameGoods(err)
		}
		return s.recordTx(ctx, tx, by.UserID, AuditEntityInspectionPlan, "switch", id, map[string]any{"company_id": by.CompanyID, "in_use": use})
	})
}

// sampleOf says how much of a quantity a version looks at: in whole pieces, and never more than there is.
func sampleOf(kind, number string, quantity fx.Decimal) (fx.Decimal, error) {
	if kind == SampleAll {
		return quantity, nil
	}
	sample, err := fx.ParseDecimal(number)
	if err != nil {
		return quantity, err
	}
	if kind == SamplePercent {
		sample = sample.Mul(quantity).Div(fx.MustDecimal("100"))
		if whole := sample.Round(0); whole.Cmp(sample) < 0 {
			sample = whole.Add(fx.MustDecimal("1"))
		} else {
			sample = whole
		}
	}
	if sample.Cmp(quantity) > 0 {
		sample = quantity
	}
	return sample, nil
}
