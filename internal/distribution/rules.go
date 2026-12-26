package distribution

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// What a rule of a warehouse asks of the loads that leave it. The last one is an expression of an earlier release, which
// nothing ever evaluated.
const (
	RuleWeight  = "WEIGHT"
	RuleVolume  = "VOLUME"
	RuleItems   = "ITEMS"
	RuleWindow  = "TIME_WINDOW"
	RuleVehicle = "VEHICLE_TYPE"
	RuleCustom  = "CUSTOM"
)

// RuleKinds are those that somebody can choose.
func RuleKinds() []string {
	return []string{RuleWeight, RuleVolume, RuleItems, RuleWindow, RuleVehicle}
}

// What happens to a load that breaks a rule: it stays, or somebody reads about it.
const (
	RuleBlocks = "BLOCK"
	RuleWarns  = "WARN"
)

// Rule is one that somebody made for a warehouse.
type Rule struct {
	ID, WarehouseID               int64
	Warehouse, Name, Kind         string
	MaxWeight, MaxVolume, MaxItem string // empty for none
	From, Until                   string // 08:00
	Vehicle, Expression, Effect   string
	Active                        bool
	Creator                       string
	CreatedAt                     time.Time
}

// VehicleTypes are the types of vehicles in both languages.
var VehicleTypes = map[string][2]string{"TRUCK": {"truk", "a truck"}, "LORRY": {"truk besar", "a lorry"}, "VAN": {"mobil boks", "a van"}, "CAR": {"mobil", "a car"}, "BIKE": {"sepeda motor", "a motorcycle"}}

// Asks says in words what a rule asks.
func (r Rule) Asks() string {
	var indonesian, english []string
	most := func(limit, unit string) {
		if limit != "" {
			indonesian, english = append(indonesian, "paling banyak "+shown(limit)+unit), append(english, "at most "+shown(limit)+unit)
		}
	}
	most(r.MaxWeight, " kg")
	most(r.MaxVolume, " m³")
	most(r.MaxItem, "")
	switch r.Kind {
	case RuleWindow:
		indonesian, english = []string{"berangkat antara " + r.From + " dan " + r.Until}, []string{"leaves between " + r.From + " and " + r.Until}
	case RuleVehicle:
		words := r.vehicle()
		indonesian, english = []string{"kendaraan sendiri adalah " + words[0]}, []string{"the own vehicle is " + words[1]}
	case RuleCustom:
		indonesian, english = []string{"tidak dapat diperiksa oleh program; matikan dan buat aturan jenis lain"}, []string{"the program cannot check it; switch it off and make one of another kind"}
	}
	return strings.Join(indonesian, ", ") + " / " + strings.Join(english, ", ")
}

func (r Rule) vehicle() [2]string {
	if words, ok := VehicleTypes[r.Vehicle]; ok {
		return words
	}
	return [2]string{r.Vehicle, r.Vehicle}
}

var printer = message.NewPrinter(language.Indonesian)

// shown is a number as pages show it.
func shown(text string) string {
	return printer.Sprint(number.Decimal(decimal(text).Float64(), number.MaxFractionDigits(4)))
}

const ruleColumns = `SELECT r.id,r.warehouse_id,w.name,r.rule_name,r.rule_type,COALESCE(TRIM_SCALE(r.max_load_weight_kg)::text,''),COALESCE(TRIM_SCALE(r.max_load_volume_cbm)::text,''),COALESCE(r.max_items_per_load::text,''),COALESCE(TO_CHAR(r.time_window_start,'HH24:MI'),''),COALESCE(TO_CHAR(r.time_window_end,'HH24:MI'),''),
		COALESCE(r.vehicle_type_required,''),COALESCE(r.custom_rule_expression,''),r.effect,r.is_active,COALESCE(NULLIF(u.name,''),u.email),r.created_at
	FROM planning_rules r JOIN warehouses w ON w.id=r.warehouse_id JOIN users u ON u.id=r.created_by WHERE r.company_id=$1`

// rulesOf lists the active rules of a warehouse.
func rulesOf(ctx context.Context, db querier, company, warehouse int64) ([]Rule, error) {
	rows, err := db.Query(ctx, ruleColumns+` AND r.warehouse_id=$2 AND r.is_active ORDER BY r.effect,r.id`, company, warehouse)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Rule])
}

// Rules lists all rules of a company, those that are off last.
func (s *Loads) Rules(ctx context.Context, company int64) ([]Rule, error) {
	rows, err := s.pool.Query(ctx, ruleColumns+` ORDER BY NOT r.is_active,w.name,r.id`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Rule])
}

// NewRule is a rule that somebody writes down. Limit is for a weight, a volume or a number of items.
type NewRule struct {
	WarehouseID                 int64
	Name, Kind, Effect, Vehicle string
	Limit                       fx.Decimal
	From, Until                 string
}

func (n NewRule) check() error {
	_, known := VehicleTypes[n.Vehicle]
	clock := func(text string) bool { _, err := time.Parse("15:04", text); return err == nil }
	switch {
	case n.WarehouseID <= 0:
		return shared.NewValidationError("", "Pilih gudang / Choose a warehouse")
	case n.Name == "":
		return shared.NewValidationError("", "Beri nama aturan ini / Give the rule a name")
	case !slices.Contains(RuleKinds(), n.Kind), n.Effect != RuleBlocks && n.Effect != RuleWarns:
		return shared.ErrInvalidInput
	case n.Kind == RuleVehicle && !known:
		return shared.NewValidationError("", "Pilih jenis kendaraan / Choose a type of vehicle")
	case n.Kind == RuleWindow && (!clock(n.From) || !clock(n.Until)):
		return shared.NewValidationError("", "Isi kedua waktu, misalnya 08:00 / Enter both times, for example 08:00")
	case slices.Contains([]string{RuleWeight, RuleVolume, RuleItems}, n.Kind) && n.Limit.IsZero():
		return shared.NewValidationError("", "Isi batas di atas nol / Enter a limit above zero")
	case n.Kind == RuleItems && (n.Limit.Cmp(n.Limit.Round(0)) != 0 || n.Limit.Cmp(fx.MustDecimal("1000000000")) > 0):
		return shared.NewValidationError("", "Isi jumlah barang tanpa desimal / Enter a number of items without decimals")
	}
	return nil
}

// AddRule makes a rule. It holds from now on, also for loads that are waiting.
func (s *Loads) AddRule(ctx context.Context, by Actor, n NewRule) error {
	if err := n.check(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO planning_rules(company_id,warehouse_id,rule_name,rule_type,effect,max_load_weight_kg,max_load_volume_cbm,max_items_per_load,time_window_start,time_window_end,vehicle_type_required,created_by)
			SELECT $1,w.id,$3,CASE WHEN $4 IN ('VOLUME','ITEMS') THEN 'CAPACITY' ELSE $4 END,$5,CASE WHEN $4='WEIGHT' THEN $6::numeric END,CASE WHEN $4='VOLUME' THEN $6::numeric END,CASE WHEN $4='ITEMS' THEN $6::numeric::int END,
				CASE WHEN $4='TIME_WINDOW' THEN $7::text::time END,CASE WHEN $4='TIME_WINDOW' THEN $8::text::time END,CASE WHEN $4='VEHICLE_TYPE' THEN $9 END,$10
			FROM warehouses w JOIN branches b ON b.id=w.branch_id WHERE w.id=$2 AND b.company_id=$1 RETURNING id`,
			by.CompanyID, n.WarehouseID, n.Name, n.Kind, n.Effect, n.Limit.String(), n.From, n.Until, n.Vehicle, by.UserID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return shared.ErrInvalidInput
		}
		if err != nil {
			return err
		}
		return s.recordRule(ctx, tx, by, id, "created", map[string]any{"name": n.Name, "kind": n.Kind, "effect": n.Effect})
	})
}

func (s *Loads) recordRule(ctx context.Context, tx pgx.Tx, by Actor, id int64, what string, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: "distribution.rule_" + what, Entity: "planning_rule", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// SwitchRule makes a rule count, or not.
func (s *Loads) SwitchRule(ctx context.Context, by Actor, id int64, on bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `UPDATE planning_rules SET is_active=$3 WHERE id=$1 AND company_id=$2`, id, by.CompanyID, on)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrRuleNotFound
		}
		return s.recordRule(ctx, tx, by, id, map[bool]string{true: "switched_on", false: "switched_off"}[on], nil)
	})
}

// Finding is what a rule, or the vehicle, says about a load.
type Finding struct {
	Rule   string // its name; empty for what is not a rule
	Text   string // in both languages
	Breaks bool
	Blocks bool // what breaks it does not leave
	Open   bool // cannot be said yet
}

// Holds reports whether the load has to stay.
func (f Finding) Holds() bool { return f.Breaks && f.Blocks }

// Total is what several documents come to. Goods without a weight or a volume are only counted.
type Total struct {
	Documents, Unweighed, Unmeasured int
	Items, Weight, Volume            fx.Decimal
}

// ShownWeight and ShownVolume are for the pages.
func (t Total) ShownWeight() string { return shown(t.Weight.String()) }

// ShownVolume is the volume as pages show it.
func (t Total) ShownVolume() string { return shown(t.Volume.String()) }

func (t *Total) add(w Waiting) {
	t.Documents++
	t.Unweighed += w.Unweighed
	t.Unmeasured += w.Unmeasured
	t.Items, t.Weight, t.Volume = t.Items.Add(decimal(w.Quantity)), t.Weight.Add(decimal(w.Weight)), t.Volume.Add(decimal(w.Volume))
}

// Carriage is who takes a load along: a vehicle on a trip with what else is on it, or a company.
type Carriage struct {
	Vehicle, Type, MaxWeight, MaxVolume string // of the vehicle; limits are empty when nobody has said them
	OtherWeight, OtherVolume            string
	Company                             string
}

// judge says what the rules of the warehouse and the vehicle make of goods that leave now.
func judge(t Total, by Carriage, rules []Rule, now time.Time) (list []Finding) {
	most := func(rule Rule, indonesian, english, unit string, has fx.Decimal, limit string) {
		if limit == "" {
			return
		}
		list = append(list, Finding{Rule: rule.Name, Blocks: rule.Effect == RuleBlocks, Breaks: has.Cmp(decimal(limit)) > 0,
			Text: fmt.Sprintf("%s %s%s, paling banyak %s%s / %s %s%s, at most %s%s", indonesian, shown(has.String()), unit, shown(limit), unit, english, shown(has.String()), unit, shown(limit), unit)})
	}
	if by.Vehicle != "" {
		vehicle := Rule{Effect: RuleBlocks}
		most(vehicle, "Kendaraan "+by.Vehicle+" membawa", "The vehicle "+by.Vehicle+" carries", " kg", t.Weight.Add(decimal(by.OtherWeight)), by.MaxWeight)
		vehicle.Effect = RuleWarns // goods can often be stacked in another way
		most(vehicle, "Kendaraan "+by.Vehicle+" membawa", "The vehicle "+by.Vehicle+" carries", " m³", t.Volume.Add(decimal(by.OtherVolume)), by.MaxVolume)
	}
	for _, rule := range rules {
		finding := Finding{Rule: rule.Name, Blocks: rule.Effect == RuleBlocks}
		switch rule.Kind {
		case RuleWindow:
			clock := now.In(shared.BusinessLocation).Format("15:04")
			inside := rule.From <= clock && clock <= rule.Until
			if rule.From > rule.Until { // over midnight
				inside = rule.From <= clock || clock <= rule.Until
			}
			finding.Breaks = !inside
			finding.Text = fmt.Sprintf("Berangkat antara %s dan %s; sekarang %s / Leaves between %s and %s; it is %s now", rule.From, rule.Until, clock, rule.From, rule.Until, clock)
		case RuleVehicle:
			words := rule.vehicle()
			finding.Text = fmt.Sprintf("Kendaraan sendiri harus %s / An own vehicle has to be %s", words[0], words[1])
			finding.Breaks, finding.Open = by.Vehicle != "" && by.Type != rule.Vehicle, by.Vehicle == "" && by.Company == ""
		case RuleCustom:
			finding.Breaks = true
			finding.Text = "Program tidak dapat memeriksa aturan ini; matikan di halaman aturan / The program cannot check this rule; switch it off on the page of the rules"
		default:
			most(rule, "Berat", "The weight is", " kg", t.Weight, rule.MaxWeight)
			most(rule, "Volume", "The volume is", " m³", t.Volume, rule.MaxVolume)
			most(rule, "Jumlah", "The quantity is", "", t.Items, rule.MaxItem)
			continue
		}
		list = append(list, finding)
	}
	missing := func(products int, indonesian, english string) {
		if products > 0 {
			list = append(list, Finding{Breaks: true, Text: fmt.Sprintf("%d produk belum punya %s, jadi muatan ini lebih dari yang tertulis / %d products have no %s yet, so this is more than it says", products, indonesian, products, english)})
		}
	}
	if weighs := by.MaxWeight != "" || slices.ContainsFunc(rules, func(r Rule) bool { return r.MaxWeight != "" }); weighs {
		missing(t.Unweighed, "berat", "weight")
	}
	if fills := by.MaxVolume != "" || slices.ContainsFunc(rules, func(r Rule) bool { return r.MaxVolume != "" }); fills {
		missing(t.Unmeasured, "volume", "volume")
	}
	return list
}

// vehicleTypes lists the types in a fixed order.
func vehicleTypes() []string { return slices.Sorted(maps.Keys(VehicleTypes)) }
