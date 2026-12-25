package mrp

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

var ErrInvalidPlanningInput = errors.New("mrp: invalid planning input")

type PlanningOrderType string

const (
	PlanningOrderBuy  PlanningOrderType = "BUY"
	PlanningOrderMake PlanningOrderType = "MAKE"
)

type LotSizingRule string

const (
	LotForLot   LotSizingRule = "LOT_FOR_LOT"
	LotMinimum  LotSizingRule = "MINIMUM"
	LotFixed    LotSizingRule = "FIXED"
	LotMultiple LotSizingRule = "MULTIPLE"
)

type PlanningKey struct {
	ProductID   int64
	WarehouseID int64
}

type PlanningDemand struct {
	PlanningKey
	DueDate   time.Time
	Quantity  float64
	SourceRef string
}

// PlanningSupply is stock, or with Order something that is on its way and could be cancelled.
type PlanningSupply struct {
	PlanningKey
	AvailableDate time.Time
	Quantity      float64
	SourceRef     string
	Order         bool
}

type PlanningPolicy struct {
	PlanningKey
	OrderType   PlanningOrderType
	LeadDays    int
	SafetyStock float64
	LotSizing   LotSizingRule
	LotQuantity float64
}

// PlanningBOM is an approved recipe in the days in which it holds; Until is zero for one without an end. Work
// orders keep a recipe of their own.
type PlanningBOM struct {
	ProductID   int64
	SKU         string
	From, Until time.Time
	ScrapPct    float64
	Lines       []PlanningBOMLine
}

type PlanningBOMLine struct {
	ComponentProductID int64
	Quantity           float64
	ScrapPct           float64
}

type PlanningInput struct {
	AsOf     time.Time
	Demands  []PlanningDemand
	Supplies []PlanningSupply
	Policies []PlanningPolicy
	BOMs     []PlanningBOM
}

type PlanningRecommendation struct {
	PlanningKey
	OrderType       PlanningOrderType
	Quantity        float64
	ReleaseDate     time.Time
	DueDate         time.Time
	DemandSourceRef string
	Late            bool
}

// Reasons why planning needs somebody to look at a product.
const (
	ReasonNoRule     = "NO_RULE"     // it is short, and nobody has said how to replenish it
	ReasonNoRecipe   = "NO_RECIPE"   // it is to be made, without an approved recipe on that day
	ReasonCircular   = "CIRCULAR"    // it is made of itself
	ReasonLateSupply = "LATE_SUPPLY" // what is on its way comes after the day on which it is needed
	ReasonNotNeeded  = "NOT_NEEDED"  // nothing needs what is on its way
	ReasonLateOrder  = "LATE_ORDER"  // it should have been ordered before today
	ReasonOverdue    = "OVERDUE"     // what is on its way should be here already; it counts, unless somebody leaves it out
	// ReasonNoWarehouse is a request that does not say where it is for, so it does not count.
	ReasonNoWarehouse = "NO_WAREHOUSE"
)

// PlanningIssue is something that planning found and cannot settle itself.
type PlanningIssue struct {
	PlanningKey
	Reason               string
	DueDate              time.Time
	Quantity             float64
	SourceRef, SupplyRef string
	AvailableDate        time.Time // of the supply
}

type PlanningResult struct {
	Recommendations []PlanningRecommendation
	Issues          []PlanningIssue
}

// SafetyStockRef is the demand of a safety stock.
const SafetyStockRef = "SAFETY-STOCK"

// Plan nets what is needed against what is there or on its way, day by day, and asks for the components of what
// is to be made. A product comes after everything that it is a component of, so only what is really made
// needs components. It is deliberately pure: the same input gives the same plan, whatever happens to
// stock and orders later. One product that cannot be planned does not stop the others.
func Plan(input PlanningInput) (PlanningResult, error) {
	p := planner{asOf: planningDay(input.AsOf), policies: map[PlanningKey]PlanningPolicy{}, recipes: map[int64][]PlanningBOM{}, demands: map[PlanningKey][]PlanningDemand{}, supplies: map[PlanningKey][]PlanningSupply{}}
	if p.asOf.IsZero() {
		return PlanningResult{}, ErrInvalidPlanningInput
	}
	for _, policy := range input.Policies {
		if _, twice := p.policies[policy.PlanningKey]; twice || !validPlanningPolicy(policy) {
			return PlanningResult{}, fmt.Errorf("%w: planning rule for product %d and warehouse %d", ErrInvalidPlanningInput, policy.ProductID, policy.WarehouseID)
		}
		p.policies[policy.PlanningKey] = policy
		if policy.SafetyStock > 0 { // is filled up even if nobody needs the product
			p.need(PlanningDemand{PlanningKey: policy.PlanningKey, DueDate: p.asOf.AddDate(0, 0, policy.LeadDays), SourceRef: SafetyStockRef})
		}
	}
	for _, recipe := range input.BOMs {
		p.recipes[recipe.ProductID] = append(p.recipes[recipe.ProductID], recipe)
	}
	for _, demand := range input.Demands {
		if demand.ProductID <= 0 || demand.WarehouseID <= 0 || demand.Quantity <= 0 || demand.DueDate.IsZero() {
			return PlanningResult{}, ErrInvalidPlanningInput
		}
		p.need(demand)
	}
	for _, supply := range input.Supplies {
		if supply.ProductID <= 0 || supply.WarehouseID <= 0 || supply.Quantity <= 0 {
			return PlanningResult{}, ErrInvalidPlanningInput
		}
		if supply.AvailableDate = planningDay(supply.AvailableDate); supply.AvailableDate.IsZero() {
			supply.AvailableDate = p.asOf
		}
		p.supplies[supply.PlanningKey] = append(p.supplies[supply.PlanningKey], supply)
	}
	for _, product := range p.parentsFirst() {
		for _, key := range p.keysOf(product) {
			p.net(key)
		}
	}
	return p.result, nil
}

type planner struct {
	asOf     time.Time
	policies map[PlanningKey]PlanningPolicy
	recipes  map[int64][]PlanningBOM
	circular map[int64]bool // products that lead back to themselves
	demands  map[PlanningKey][]PlanningDemand
	supplies map[PlanningKey][]PlanningSupply
	result   PlanningResult
}

func (p *planner) need(demand PlanningDemand) {
	demand.DueDate = planningDay(demand.DueDate)
	p.demands[demand.PlanningKey] = append(p.demands[demand.PlanningKey], demand)
}

// parentsFirst puts every product before its components.
func (p *planner) parentsFirst() []int64 {
	const visiting, done = 1, 2
	state := map[int64]int{}
	p.circular = map[int64]bool{}
	var order []int64
	var visit func(int64)
	visit = func(product int64) {
		state[product] = visiting
		for _, recipe := range p.recipes[product] {
			for _, line := range recipe.Lines {
				switch state[line.ComponentProductID] {
				case visiting:
					p.circular[product] = true
				case 0:
					visit(line.ComponentProductID)
				}
			}
		}
		state[product] = done
		order = append(order, product)
	}
	var products []int64
	for product := range p.recipes {
		products = append(products, product)
	}
	for key := range p.demands {
		products = append(products, key.ProductID)
	}
	for key := range p.supplies {
		products = append(products, key.ProductID)
	}
	slices.Sort(products)
	for _, product := range products {
		if state[product] == 0 {
			visit(product)
		}
	}
	slices.Reverse(order)
	return order
}

// keysOf lists the warehouses in which a product is needed or expected.
func (p *planner) keysOf(product int64) []PlanningKey {
	var keys []PlanningKey
	for key := range p.demands {
		if key.ProductID == product {
			keys = append(keys, key)
		}
	}
	for key := range p.supplies {
		if _, listed := p.demands[key]; key.ProductID == product && !listed {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b PlanningKey) int { return int(a.WarehouseID - b.WarehouseID) })
	return keys
}

// day is what is needed of a product on a day.
type day struct {
	due      time.Time
	quantity float64
	refs     []string
}

func (p *planner) days(key PlanningKey) []day {
	demands := p.demands[key]
	slices.SortStableFunc(demands, func(a, b PlanningDemand) int {
		if c := a.DueDate.Compare(b.DueDate); c != 0 {
			return c
		}
		return strings.Compare(a.SourceRef, b.SourceRef)
	})
	var days []day
	for _, demand := range demands {
		if len(days) == 0 || !days[len(days)-1].due.Equal(demand.DueDate) {
			days = append(days, day{due: demand.DueDate})
		}
		last := &days[len(days)-1]
		last.quantity += demand.Quantity
		if !slices.Contains(last.refs, demand.SourceRef) {
			last.refs = append(last.refs, demand.SourceRef)
		}
	}
	return days
}

// ref names what a day is for; the first few say enough.
func (d day) ref() string {
	refs := d.refs
	if len(refs) > 1 { // others come first, as the safety stock needs nothing by itself
		refs = slices.DeleteFunc(slices.Clone(refs), func(ref string) bool { return ref == SafetyStockRef })
	}
	if len(refs) > 4 {
		return strings.Join(refs[:4], ", ") + fmt.Sprintf(" (+%d)", len(refs)-4)
	}
	return strings.Join(refs, ", ")
}

// enough is less than the smallest quantity there is.
const enough = 0.00005

func (p *planner) net(key PlanningKey) {
	supplies := p.supplies[key]
	slices.SortStableFunc(supplies, func(a, b PlanningSupply) int {
		if a.Order != b.Order { // stock is there, also for what was needed yesterday
			return map[bool]int{false: -1, true: 1}[a.Order]
		}
		if c := a.AvailableDate.Compare(b.AvailableDate); c != 0 {
			return c
		}
		return strings.Compare(a.SourceRef, b.SourceRef)
	})
	policy, ruled := p.policies[key]
	available, next := 0.0, 0
	for _, d := range p.days(key) {
		for next < len(supplies) && (!supplies[next].Order || !supplies[next].AvailableDate.After(d.due)) {
			available += supplies[next].Quantity
			next++
		}
		available -= d.quantity
		// What comes later is used before anything is ordered twice.
		for available < policy.SafetyStock-enough && next < len(supplies) {
			late := supplies[next]
			if available < -enough {
				p.issue(PlanningIssue{PlanningKey: key, Reason: ReasonLateSupply, DueDate: d.due, Quantity: roundUp(min(late.Quantity, -available)), SourceRef: d.ref(), SupplyRef: late.SourceRef, AvailableDate: late.AvailableDate})
			}
			available += late.Quantity
			next++
		}
		required := policy.SafetyStock - available
		if required < enough {
			continue
		}
		if !ruled {
			p.issue(PlanningIssue{PlanningKey: key, Reason: ReasonNoRule, DueDate: d.due, Quantity: roundUp(required), SourceRef: d.ref()})
			available = 0
			continue
		}
		order := PlanningRecommendation{PlanningKey: key, OrderType: policy.OrderType, Quantity: lotSizedQuantity(required, policy), ReleaseDate: d.due.AddDate(0, 0, -policy.LeadDays), DueDate: d.due, DemandSourceRef: d.ref()}
		order.Late = order.ReleaseDate.Before(p.asOf)
		available += order.Quantity
		p.result.Recommendations = append(p.result.Recommendations, order)
		if order.Late {
			p.issue(PlanningIssue{PlanningKey: key, Reason: ReasonLateOrder, DueDate: d.due, Quantity: order.Quantity, SourceRef: order.DemandSourceRef})
		}
		if order.OrderType == PlanningOrderMake {
			p.components(order)
		}
	}
	if !ruled {
		return // nobody wants to have it planned
	}
	for ; next < len(supplies); next++ {
		available += supplies[next].Quantity
	}
	for _, s := range slices.Backward(supplies) {
		if s.Order && available-s.Quantity > policy.SafetyStock-enough {
			available -= s.Quantity
			p.issue(PlanningIssue{PlanningKey: key, Reason: ReasonNotNeeded, DueDate: s.AvailableDate, Quantity: s.Quantity, SupplyRef: s.SourceRef, AvailableDate: s.AvailableDate})
		}
	}
}

// components asks for what an order consumes, on the day on which it begins.
func (p *planner) components(order PlanningRecommendation) {
	starts := order.ReleaseDate
	if order.Late {
		starts = p.asOf
	}
	recipe, found := p.recipe(order.ProductID, starts)
	reason := ""
	switch {
	case !found:
		reason = ReasonNoRecipe
	case p.circular[order.ProductID]:
		reason = ReasonCircular
	}
	if reason != "" {
		p.issue(PlanningIssue{PlanningKey: order.PlanningKey, Reason: reason, DueDate: starts, Quantity: order.Quantity, SourceRef: order.DemandSourceRef})
		return
	}
	for _, line := range recipe.Lines {
		p.need(PlanningDemand{PlanningKey: PlanningKey{ProductID: line.ComponentProductID, WarehouseID: order.WarehouseID}, DueDate: order.ReleaseDate,
			Quantity: materialQuantity(order.Quantity, line.Quantity, recipe.ScrapPct, line.ScrapPct), SourceRef: order.DemandSourceRef + " → " + recipe.SKU})
	}
}

func (p *planner) recipe(product int64, on time.Time) (PlanningBOM, bool) {
	for _, recipe := range p.recipes[product] {
		if !recipe.From.After(on) && (recipe.Until.IsZero() || !recipe.Until.Before(on)) {
			return recipe, true
		}
	}
	return PlanningBOM{}, false
}

func (p *planner) issue(issue PlanningIssue) { p.result.Issues = append(p.result.Issues, issue) }

func lotSizedQuantity(required float64, policy PlanningPolicy) float64 {
	switch policy.LotSizing {
	case LotMinimum:
		return roundUp(math.Max(required, policy.LotQuantity))
	case LotFixed, LotMultiple:
		return roundUp(math.Ceil(required/policy.LotQuantity-1e-9) * policy.LotQuantity)
	default:
		return roundUp(required)
	}
}

// roundUp gives a quantity the four decimals that stock has, never less than what is needed.
func roundUp(quantity float64) float64 { return math.Ceil(quantity*10000-1e-6) / 10000 }

func validPlanningPolicy(policy PlanningPolicy) bool {
	if policy.ProductID <= 0 || policy.WarehouseID <= 0 || policy.LeadDays < 0 || policy.SafetyStock < 0 || policy.LotQuantity < 0 || (policy.OrderType != PlanningOrderBuy && policy.OrderType != PlanningOrderMake) {
		return false
	}
	switch policy.LotSizing {
	case LotForLot:
		return true
	case LotMinimum, LotFixed, LotMultiple:
		return policy.LotQuantity > 0
	default:
		return false
	}
}

func planningDay(value time.Time) time.Time {
	if value.IsZero() {
		return time.Time{}
	}
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}
