package consol

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
)

// MissingRatesError says which rates a statement needs. Without them its amounts would be
// of several currencies, so there is no statement.
type MissingRatesError struct {
	Pairs  []string
	Period string
}

func (e *MissingRatesError) Error() string {
	return fmt.Sprintf("consol: no rates for %s in %s", strings.Join(e.Pairs, ", "), e.Period)
}

// UserMessage tells the user what to enter.
func (e *MissingRatesError) UserMessage() string {
	pairs := strings.Join(e.Pairs, ", ")
	return fmt.Sprintf("Kurs %s untuk %s belum diisi, jadi laporan ini tidak dapat dibuat / The rates %s for %s are missing, so this report cannot be made", pairs, e.Period, pairs, e.Period)
}

type fxRepository interface {
	GetGroup(ctx context.Context, groupID int64) (name, currency string, err error)
	MemberCurrencies(ctx context.Context, groupID int64) (map[int64]string, error)
	FxRateForPeriod(ctx context.Context, asOf time.Time, pair string) (fx.Quote, error)
	Unmapped(ctx context.Context, groupID int64, companies []int64, period string, result bool) ([]string, error)
}

// members are the companies of one statement, with the rate of each to the currency of
// the group.
type members struct {
	group     string // its name
	currency  string // of the group
	companies []int64
	rates     map[int64]float64 // by company
	mixed     bool              // they keep their books in several currencies
	foreign   bool              // one of them in another than the group
}

// chosen reads the members of a statement. entities picks some of them; none means all.
// rate picks the rate of a quote that the statement uses.
func chosen(ctx context.Context, repo fxRepository, groupID int64, period string, entities []int64, rate func(fx.Quote) float64) (members, error) {
	var m members
	name, currency, err := repo.GetGroup(ctx, groupID)
	if err != nil {
		return m, err
	}
	m.group = name
	m.currency = strings.ToUpper(strings.TrimSpace(currency))
	currencies, err := repo.MemberCurrencies(ctx, groupID)
	if err != nil {
		return m, err
	}
	if len(entities) == 0 {
		for id := range currencies {
			entities = append(entities, id)
		}
	}
	month, err := time.Parse("2006-01", period)
	if err != nil {
		return m, fmt.Errorf("consol: period %q: %w", period, err)
	}
	m.rates = make(map[int64]float64, len(entities))
	used, missing := map[string]float64{}, []string{}
	for _, id := range entities {
		own, member := currencies[id]
		if !member {
			return m, fmt.Errorf("%w: company %d, group %d", ErrNotMember, id, groupID)
		}
		if own = strings.ToUpper(strings.TrimSpace(own)); own == "" {
			own = m.currency
		}
		value, known := used[own]
		if !known {
			value = 1
			if own != m.currency {
				m.foreign = true
				if value, err = exchange(ctx, repo, month, own, m.currency, rate); err != nil {
					return m, err
				}
				if value <= 0 {
					missing = append(missing, own+m.currency)
				}
			}
			used[own] = value
		}
		m.rates[id] = value
		if !slices.Contains(m.companies, id) {
			m.companies = append(m.companies, id)
		}
	}
	m.mixed = len(used) > 1
	if len(missing) > 0 {
		sort.Strings(missing)
		return m, &MissingRatesError{Pairs: missing, Period: period}
	}
	return m, nil
}

// exchange returns what one unit of a currency is worth in another, zero when nobody said.
// Rates have six decimals, too few for one such as 0.00006, so below 1 the pair is read
// the other way round when that is known.
func exchange(ctx context.Context, repo fxRepository, month time.Time, from, to string, rate func(fx.Quote) float64) (float64, error) {
	read := func(pair string) (float64, error) {
		quote, err := repo.FxRateForPeriod(ctx, month, pair)
		if errors.Is(err, ErrFxRateNotFound) {
			return 0, nil
		}
		return rate(quote), err
	}
	value, err := read(from + to)
	if err != nil || value >= 1 {
		return value, err
	}
	reverse, err := read(to + from)
	if err == nil && reverse > 0 {
		value = 1 / reverse
	}
	return value, err
}

// balances reports whether a difference is nothing, given the size of what was added up:
// a float64 has some sixteen digits.
func balances(difference, size float64) bool {
	return math.Abs(difference) <= max(0.01, math.Abs(size)*1e-13)
}

// amount is what the members have in one group account.
type amount struct {
	local, group float64
	members      []MemberShare // in the currency of the group
}

// of adds up a row for the chosen members. ok is false when none of them has the account.
func (m members) of(row ConsolBalanceByTypeQueryRow) (a amount, ok bool, err error) {
	shares, err := ParseMembers(row.MembersJSON)
	if err != nil {
		return a, false, fmt.Errorf("consol: members of account %s: %w", row.GroupAccountCode, err)
	}
	for _, share := range shares {
		rate, included := m.rates[share.CompanyID]
		if !included {
			continue
		}
		a.local += share.LocalAmount
		share.LocalAmount *= rate
		a.group += share.LocalAmount
		a.members = append(a.members, share)
	}
	return a, len(a.members) > 0, nil
}

// parts adds up a figure by member.
type parts struct {
	names   map[int64]string
	amounts map[int64]float64
}

func (p *parts) add(shares []MemberShare, sign float64) {
	if p.names == nil {
		p.names, p.amounts = map[int64]string{}, map[int64]float64{}
	}
	for _, share := range shares {
		p.names[share.CompanyID] = share.CompanyName
		p.amounts[share.CompanyID] += sign * share.LocalAmount
	}
}

// list returns the parts, the largest first, with their percentage of the whole.
func (p *parts) list() []Contribution {
	var whole float64
	for _, amount := range p.amounts {
		whole += amount
	}
	list := make([]Contribution, 0, len(p.amounts))
	for id, amount := range p.amounts {
		c := Contribution{Entity: p.names[id], Amount: amount}
		if whole != 0 {
			c.Percent = amount / whole * 100
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Amount != list[j].Amount {
			return list[i].Amount > list[j].Amount
		}
		return list[i].Entity < list[j].Entity
	})
	return list
}

// Undistributed is the line of the equity for what the members earned: no closing journal
// is posted, so it is in their revenue and expense accounts.
const Undistributed = "Laba yang belum dibagikan / Undistributed earnings"

func isResult(accountType string) bool {
	switch strings.ToUpper(accountType) {
	case "REVENUE", "INCOME", "EXPENSE", "COGS":
		return true
	}
	return false
}
