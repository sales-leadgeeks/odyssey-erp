package qms

import (
	"strings"
	"testing"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestObjectivesAreChecked: what is wrong with an objective is said before anything is read or written.
func TestObjectivesAreChecked(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	before := start.AddDate(0, 0, -1)
	good := ObjectiveInput{Name: " FPY ", Kind: "FPY", Target: "98.50", Unit: "%", Frequency: "MONTHLY", Status: ObjectiveActive, OwnerID: 1, StartDate: start, EndDate: &start}
	for name, test := range map[string]struct {
		change func(*ObjectiveInput)
		says   string
	}{
		"good":                    {func(*ObjectiveInput) {}, ""},
		"negative target":         {func(in *ObjectiveInput) { in.Target = "-1.5" }, ""},
		"no name":                 {func(in *ObjectiveInput) { in.Name = " " }, "a name"},
		"long name":               {func(in *ObjectiveInput) { in.Name = strings.Repeat("x", 201) }, "a name"},
		"long unit":               {func(in *ObjectiveInput) { in.Unit = strings.Repeat("x", 21) }, "too long"},
		"no kind":                 {func(in *ObjectiveInput) { in.Kind = "" }, "Choose the kind"},
		"no frequency":            {func(in *ObjectiveInput) { in.Frequency = "SOMETIMES" }, "how often"},
		"no status":               {func(in *ObjectiveInput) { in.Status = "" }, "the status"},
		"nobody":                  {func(in *ObjectiveInput) { in.OwnerID = 0 }, "who is responsible"},
		"no start":                {func(in *ObjectiveInput) { in.StartDate = time.Time{} }, "when it starts"},
		"ends before":             {func(in *ObjectiveInput) { in.EndDate = &before }, "does not end before"},
		"no target":               {func(in *ObjectiveInput) { in.Target = "" }, "number"},
		"not a number":            {func(in *ObjectiveInput) { in.Target = "NaN" }, "number"},
		"too large":               {func(in *ObjectiveInput) { in.Target = "1000000000" }, "nine digits"},
		"more digits than stored": {func(in *ObjectiveInput) { in.Target = "0.1234567" }, "six after"},
	} {
		t.Run(name, func(t *testing.T) {
			in := good
			test.change(&in)
			err := in.check()
			if test.says == "" {
				if err != nil || in.Name != "FPY" {
					t.Fatalf("refused: %v, %+v", err, in)
				}
				return
			}
			if err == nil || !strings.Contains(shared.UserMessage(err), test.says) {
				t.Fatalf("got %v, want %q", err, test.says)
			}
			if _, err := NewService(nil).SaveObjective(t.Context(), By{CompanyID: 1, UserID: 1}, 0, in); err == nil {
				t.Fatal("saved")
			}
		})
	}
}
