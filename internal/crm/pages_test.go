package crm

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// TestPagesOfTheCRMRender: with everything, and with nothing in the optional fields.
func TestPagesOfTheCRMRender(t *testing.T) {
	engine, err := view.NewEngine()
	require.NoError(t, err)
	now, id := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC), int64(7)
	allowed := map[string]any{"Currency": "IDR", "Types": ActivityTypes, "Creates": true, "Edits": true, "Converts": true, "Assigns": true}
	activities, events := []Activity{{ID: 1, Type: "CALL", Subject: "Call", DueAt: &now}, {ID: 2, Type: "NOTE", CompletedAt: &now}}, []Event{{EventType: "WON", Details: `{"stage":"Won","reason":"price"}`, CreatedAt: now}}
	for name, data := range map[string]map[string]any{
		"pipeline":           {"Stages": []Stage{{ID: 1, Name: "Qualified"}}, "Opportunities": []Opportunity{{ID: 1, StageID: 1, CloseDate: &now}, {ID: 2, StageID: 1}}, "Leads": []Lead{{ID: 1, Status: "NEW", Source: "X"}, {ID: 2, Status: "DISQUALIFIED"}}},
		"lead_detail":        {"Lead": Lead{ID: 1, Status: "NEW", Name: "Ayu", ContactID: &id}, "Activities": activities, "Events": events},
		"opportunity_detail": {"Opportunity": Opportunity{ID: 1, Status: "OPEN", ContactID: &id, LeadID: &id, CustomerID: &id, QuotationID: &id, CloseDate: &now}, "Next": []Stage{{ID: 2}}, "Activities": activities, "Events": events},
		"dashboard":          {"WonCount": int64(1), "WonValue": 1.5, "LostCount": int64(0), "LostValue": 0.0, "Reasons": []ReasonTotal{{Reason: "price", Count: 1}}},
		"contacts":           {"Contacts": []Contact{{ID: 1, Name: "Ayu"}}, "Search": "a", "Previous": 0, "Next": 2},
		"contact":            {"Contact": Contact{ID: 1, Name: "Ayu", CustomerID: &id, Customer: "Toko"}, "Opportunities": []Opportunity{{ID: 1}}},
		"conversion":         {"Opportunity": Opportunity{ID: 1}, "Form": map[string]string{}, "Lines": nil, "Blank": salesshared.FormLine{}},
	} {
		for key, value := range allowed {
			data[key] = value
		}
		assert.NoError(t, engine.Render(httptest.NewRecorder(), "pages/crm/"+name+".html", view.TemplateData{Data: data}), name)
	}
	require.NoError(t, engine.Render(httptest.NewRecorder(), "pages/crm/lead_detail.html", view.TemplateData{Data: map[string]any{"Lead": Lead{Status: "DISQUALIFIED"}}}))
	require.NoError(t, engine.Render(httptest.NewRecorder(), "pages/crm/opportunity_detail.html", view.TemplateData{Data: map[string]any{"Opportunity": Opportunity{Status: "WON"}, "Currency": "IDR"}}))
}
