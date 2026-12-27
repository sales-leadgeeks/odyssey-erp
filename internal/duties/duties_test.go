package duties

import (
	"slices"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// TestDutiesAreOfKnownKinds, which people find on the page on which they choose. What comes once a day is one notice for
// each kind, so each has one duty.
func TestDutiesAreOfKnownKinds(t *testing.T) {
	routes := map[string]string{}
	for _, group := range notifications.Kinds {
		for _, kind := range group.Kinds {
			routes[kind.Type] = kind.Route
		}
	}
	once := map[string]bool{}
	for i, duty := range slices.Concat(Soon, Daily) {
		if routes[duty.Kind] == "" {
			t.Errorf("%s is not among the kinds", duty.Kind)
		}
		if i >= len(Soon) && (once[duty.Kind] || routes[duty.Kind] != duty.Route) {
			t.Errorf("%s: twice, or about %s in one list and %s in the other", duty.Kind, routes[duty.Kind], duty.Route)
		}
		once[duty.Kind] = true
		if len(duty.Opens) == 0 || !strings.Contains(duty.Title, " / ") || !strings.HasPrefix(duty.List, "/") {
			t.Errorf("%s: %+v", duty.Kind, duty)
		}
	}
}
