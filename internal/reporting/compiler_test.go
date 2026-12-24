package reporting

import (
	"context"
	"strings"
	"testing"
)

func TestSafeCompilerBuildsTenantScopedParameterizedPlan(t *testing.T) {
	companyID := int64(1)
	actorID := int64(2)
	dataset := &DatasetDefinition{
		SourceTable: "analytics_finance_cube",
		Fields: map[string]DatasetField{
			"period":   {Name: "period", IsDimension: true},
			"revenue":  {Name: "revenue", IsMeasure: true},
			"currency": {Name: "currency"},
		},
	}
	plan, err := NewSafeCompiler().Compile(context.Background(), companyID, actorID, dataset, ReportQuery{
		Dimensions: []string{"period"},
		Measures:   []string{"revenue"},
		Filters:    []Filter{{Field: "currency", Operator: "=", Value: "IDR"}},
		RowLimit:   20000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`SELECT "period", SUM("revenue") AS "revenue"`,
		`FROM "analytics_finance_cube"`,
		`company_id = $1 AND "currency" = $2`,
		`GROUP BY "period"`,
		"LIMIT 10000",
	} {
		if !strings.Contains(plan.SQL, want) {
			t.Fatalf("SQL missing %q: %s", want, plan.SQL)
		}
	}
	if len(plan.Args) != 2 || plan.Args[0] != companyID || plan.Args[1] != "IDR" || plan.CostLimit != 1000 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestSafeCompilerRejectsUnapprovedQueries(t *testing.T) {
	dataset := &DatasetDefinition{SourceTable: "safe_table", Fields: map[string]DatasetField{
		"period":  {Name: "period", IsDimension: true},
		"revenue": {Name: "revenue", IsMeasure: true},
	}}
	compiler := NewSafeCompiler()
	for _, query := range []ReportQuery{
		{},
		{Dimensions: []string{"unknown"}},
		{Measures: []string{"unknown"}},
		{Dimensions: []string{"period"}, Filters: []Filter{{Field: "unknown", Operator: "=", Value: "x"}}},
		{Dimensions: []string{"period"}, Filters: []Filter{{Field: "period", Operator: "= $1 OR 1=1 --", Value: "x"}}},
		{Dimensions: []string{"period"}, Filters: []Filter{{Field: "period", Value: "x"}}},
		{Dimensions: []string{"period"}, Filters: []Filter{{Field: "period", Operator: "LIKE", Value: "x"}}},
	} {
		if _, err := compiler.Compile(context.Background(), int64(1), int64(2), dataset, query); err == nil {
			t.Fatalf("query %+v unexpectedly compiled", query)
		}
	}
}

func TestSafeCompilerQuotesNamesAndKnowsItsComparisons(t *testing.T) {
	dataset := &DatasetDefinition{SourceTable: "safe_table", Fields: map[string]DatasetField{`period" --`: {IsDimension: true}}}
	for operator, want := range map[string]string{"=": "= $2", "<>": "<> $2", "<": "< $2", "<=": "<= $2", ">": "> $2", ">=": ">= $2", " in ": "= ANY($2)"} {
		plan, err := NewSafeCompiler().Compile(context.Background(), 1, 2, dataset, ReportQuery{Dimensions: []string{`period" --`}, Filters: []Filter{{Field: `period" --`, Operator: operator, Value: "x"}}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.SQL, `AND "period"" --" `+want+" GROUP BY") {
			t.Fatalf("%s: %s", operator, plan.SQL)
		}
	}
	if _, err := NewSafeCompiler().Compile(context.Background(), 1, 2, &DatasetDefinition{Key: "other", Fields: dataset.Fields}, ReportQuery{Dimensions: []string{`period" --`}}); err == nil {
		t.Fatal("a dataset without a source compiled")
	}
}
