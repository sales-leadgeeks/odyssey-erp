package sourcing

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// A scorecard says what a supplier did in a month, from documents that are there. Whatever there is no document for has
// no score.
const (
	ScoreDraft     = "DRAFT"
	ScorePublished = "PUBLISHED"

	scoreEntity = "supplier_scorecard"
	scoreRows   = 50
)

// Weights are how much each part of a scorecard counts, 100 together.
type Weights struct{ Delivery, Quality, Price, Answers, Judgement int32 }

// usualWeights count for a company that has chosen none; they are the defaults of the table as well.
var usualWeights = Weights{Delivery: 35, Quality: 25, Price: 20, Answers: 10, Judgement: 10}

// Fact is a document that a scorecard was made from.
type Fact struct {
	Kind   string `json:"kind"`
	Order  int64  `json:"order,omitempty"`
	ID     int64  `json:"id"`
	Number string `json:"number"`
	Day    string `json:"day"`
	Good   string `json:"good"` // per cent
	Note   string `json:"note,omitempty"`
}

// part is a kind of facts with what they come to; empty when there are none.
type part struct {
	score string
	count int32
}

// measured is what the facts about a supplier say.
type measured struct {
	facts                             []Fact
	orders                            int32
	delivery, quality, price, answers part
}

func measure(rows []sqlc.SupplierFactsRow) measured {
	m, sums, orders := measured{}, map[string]fx.Decimal{}, map[int64]bool{}
	parts := map[string]*part{"DELIVERY": &m.delivery, "QUALITY": &m.quality, "PRICE": &m.price, "ANSWERS": &m.answers}
	for _, row := range rows {
		m.facts = append(m.facts, Fact{Kind: row.Kind, Order: row.OrderID, ID: row.DocumentID, Number: row.Number, Day: dayText(row.Day.Time), Good: short(row.Good), Note: row.Note})
		if row.OrderID != 0 {
			orders[row.OrderID] = true
		}
		parts[row.Kind].count++
		sums[row.Kind] = sums[row.Kind].Add(decimal(row.Good))
	}
	for kind, one := range parts {
		if one.count > 0 {
			one.score = sums[kind].Div(fx.Exact(float64(one.count))).Round(2).String()
		}
	}
	m.orders = int32(len(orders)) // #nosec G115 -- the orders of one supplier in a month
	return m
}

// total weighs the parts that have a score; empty when none of them counts.
func total(w Weights, delivery, quality, price, answers, judgement string) string {
	sum, weight := nothing, nothing
	for _, one := range []struct {
		score  string
		weight int32
	}{{delivery, w.Delivery}, {quality, w.Quality}, {price, w.Price}, {answers, w.Answers}, {judgement, w.Judgement}} {
		if one.score != "" {
			counts := fx.Exact(float64(one.weight))
			sum, weight = sum.Add(decimal(one.score).Mul(counts)), weight.Add(counts)
		}
	}
	if weight.IsZero() {
		return ""
	}
	return sum.Div(weight).Round(2).String()
}

// Weights returns those of a company.
func (s *Service) Weights(ctx context.Context, companyID int64) (Weights, error) {
	return weightsOf(ctx, s.q, companyID)
}

func weightsOf(ctx context.Context, q *sqlc.Queries, companyID int64) (Weights, error) {
	settings, err := settingsOf(ctx, q, companyID)
	return Weights{settings.WeightDelivery, settings.WeightQuality, settings.WeightPrice, settings.WeightAnswers, settings.WeightJudgement}, err
}

// ScoreMonth makes the scorecards of a month that are missing, one for each supplier that there is something to say
// about, and returns how many. It runs in the worker.
func (s *Service) ScoreMonth(ctx context.Context, companyID int64, month time.Time) (made int, err error) {
	rows, err := s.q.SupplierFacts(ctx, sqlc.SupplierFactsParams{CompanyID: companyID, FromDay: date(month), UntilDay: date(month.AddDate(0, 1, 0))})
	if err != nil {
		return 0, err
	}
	done, err := s.q.SuppliersWithScorecard(ctx, sqlc.SuppliersWithScorecardParams{CompanyID: companyID, Month: date(month)})
	if err != nil {
		return 0, err
	}
	w, err := s.Weights(ctx, companyID)
	if err != nil {
		return 0, err
	}
	for len(rows) > 0 {
		n := slices.IndexFunc(rows, func(row sqlc.SupplierFactsRow) bool { return row.SupplierID != rows[0].SupplierID })
		if n < 0 {
			n = len(rows)
		}
		supplier, m := rows[0].SupplierID, measure(rows[:n])
		rows = rows[n:]
		if slices.Contains(done, supplier) {
			continue
		}
		facts, err := json.Marshal(m.facts)
		if err != nil {
			return made, err
		}
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			q := sqlc.New(tx)
			if err := q.LockSupplierForScorecard(ctx, sqlc.LockSupplierForScorecardParams{ID: supplier, CompanyID: companyID}); err != nil {
				return err
			}
			added, err := q.AddScorecard(ctx, sqlc.AddScorecardParams{CompanyID: companyID, SupplierID: supplier, Month: date(month), LastDay: date(month.AddDate(0, 1, -1)), Facts: facts, Orders: m.orders,
				Delivery: m.delivery.score, DeliveryCount: m.delivery.count, WeightDelivery: w.Delivery, Quality: m.quality.score, QualityCount: m.quality.count, WeightQuality: w.Quality,
				Price: m.price.score, PriceCount: m.price.count, WeightPrice: w.Price, Answers: m.answers.score, AnswersCount: m.answers.count, WeightAnswers: w.Answers, WeightJudgement: w.Judgement,
				Total: total(w, m.delivery.score, m.quality.score, m.price.score, m.answers.score, "")})
			made += int(added)
			return err
		})
		if err != nil {
			return made, err
		}
	}
	return made, nil
}

// draftScore locks a scorecard that is not published and is still what the page showed.
func draftScore(ctx context.Context, q *sqlc.Queries, by Actor, id int64, was string) (sqlc.LockScorecardRow, error) {
	card, err := q.LockScorecard(ctx, sqlc.LockScorecardParams{ID: id, CompanyID: by.CompanyID})
	if err != nil {
		return card, noRow(err)
	}
	if card.Status != ScoreDraft || seen(card.UpdatedAt) != was {
		return card, ErrMovedOn
	}
	return card, nil
}

// MeasureAgain looks at the documents again, for a draft: goods may have gone back since. It weighs them as the company
// does now, and keeps the judgement.
func (s *Service) MeasureAgain(ctx context.Context, by Actor, id int64, was string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		card, err := draftScore(ctx, q, by, id, was)
		if err != nil {
			return err
		}
		rows, err := q.SupplierFacts(ctx, sqlc.SupplierFactsParams{CompanyID: by.CompanyID, SupplierID: card.SupplierID, FromDay: card.Month, UntilDay: date(card.Month.Time.AddDate(0, 1, 0))})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return refuse("Tidak ada lagi dokumen bulan itu untuk dinilai / There is no document of that month left to go by")
		}
		w, err := weightsOf(ctx, q, by.CompanyID)
		if err != nil {
			return err
		}
		m := measure(rows)
		facts, err := json.Marshal(m.facts)
		if err != nil {
			return err
		}
		if err := q.MeasureScorecard(ctx, sqlc.MeasureScorecardParams{ID: id, CompanyID: by.CompanyID, Facts: facts, Orders: m.orders,
			Delivery: m.delivery.score, DeliveryCount: m.delivery.count, WeightDelivery: w.Delivery, Quality: m.quality.score, QualityCount: m.quality.count, WeightQuality: w.Quality,
			Price: m.price.score, PriceCount: m.price.count, WeightPrice: w.Price, Answers: m.answers.score, AnswersCount: m.answers.count, WeightAnswers: w.Answers, WeightJudgement: w.Judgement,
			Total: total(w, m.delivery.score, m.quality.score, m.price.score, m.answers.score, card.Judgement)}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "measure", scoreEntity, id, map[string]any{"documents": len(rows)})
	})
}

// Judge adds what somebody thinks of the supplier in that month, from 0 to 100 and in words.
func (s *Service) Judge(ctx context.Context, by Actor, id int64, was, score, note string) error {
	points, err := quantity(score)
	if err != nil || points.Cmp(fx.MustDecimal("100")) > 0 {
		return refuse("Isi nilai antara 0 dan 100 / Enter a score between 0 and 100")
	}
	if note, err = reasonOf(note); err != nil {
		return err
	}
	judgement := points.Round(2).String()
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		card, err := draftScore(ctx, q, by, id, was)
		if err != nil {
			return err
		}
		w := Weights{card.WeightDelivery, card.WeightQuality, card.WeightPrice, card.WeightAnswers, card.WeightJudgement}
		if err := q.JudgeScorecard(ctx, sqlc.JudgeScorecardParams{ID: id, CompanyID: by.CompanyID, ActorID: by.UserID, Judgement: judgement, Note: note, Total: total(w, card.Delivery, card.Quality, card.Price, card.Answers, judgement)}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "judge", scoreEntity, id, map[string]any{"score": short(judgement), "note": note})
	})
}

// PublishScore makes a scorecard final.
func (s *Service) PublishScore(ctx context.Context, by Actor, id int64, was string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		card, err := draftScore(ctx, q, by, id, was)
		if err != nil {
			return err
		}
		if err := q.PublishScorecard(ctx, sqlc.PublishScorecardParams{ID: id, CompanyID: by.CompanyID, ActorID: by.UserID}); err != nil {
			return err
		}
		return audit(ctx, tx, by, "publish", scoreEntity, id, map[string]any{"supplier_id": card.SupplierID, "month": dayText(card.Month.Time)})
	})
}

// Scorecard is one as its page shows it.
type Scorecard struct {
	sqlc.GetScorecardRow
	Parts []ScorePart
}

// ScorePart is a part of a scorecard with the documents behind it.
type ScorePart struct {
	Kind   string
	Score  string // empty when there is nothing to say
	Weight int32
	Count  int32
	Facts  []Fact
}

// Seen goes into the forms of the page.
func (c Scorecard) Seen() string { return seen(c.UpdatedAt) }

// Scorecard returns one of the company.
func (s *Service) Scorecard(ctx context.Context, companyID, id int64) (c Scorecard, err error) {
	if c.GetScorecardRow, err = s.q.GetScorecard(ctx, sqlc.GetScorecardParams{ID: id, CompanyID: companyID}); err != nil {
		return c, noRow(err)
	}
	var facts []Fact
	if err := json.Unmarshal(c.Facts, &facts); err != nil {
		return c, err
	}
	c.Parts = []ScorePart{{Kind: "DELIVERY", Score: c.Delivery, Weight: c.WeightDelivery, Count: c.DeliveryCount}, {Kind: "QUALITY", Score: c.Quality, Weight: c.WeightQuality, Count: c.QualityCount},
		{Kind: "PRICE", Score: c.Price, Weight: c.WeightPrice, Count: c.PriceCount}, {Kind: "ANSWERS", Score: c.Answers, Weight: c.WeightAnswers, Count: c.AnswersCount}}
	for i := range c.Parts {
		for _, fact := range facts {
			if fact.Kind == c.Parts[i].Kind {
				c.Parts[i].Facts = append(c.Parts[i].Facts, fact)
			}
		}
	}
	return c, nil
}

// Course returns the published scorecards of a supplier, the newest first and a year at most.
func (s *Service) Course(ctx context.Context, companyID, supplierID int64) ([]sqlc.ListScorecardsRow, error) {
	return s.q.ListScorecards(ctx, sqlc.ListScorecardsParams{CompanyID: companyID, SupplierID: supplierID, State: ScorePublished, RowLimit: 12})
}

// lastMonth is the first day of the month before that of a day.
func lastMonth(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month()-1, 1, 0, 0, 0, 0, time.UTC)
}

// month reads a month of a form or an address, such as 2026-11; zero is none.
func month(text string) time.Time {
	first, err := time.Parse("2006-01", text)
	if err != nil {
		return time.Time{}
	}
	return first
}
