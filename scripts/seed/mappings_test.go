package main

import (
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
)

// TestEveryPostingHasAnAccount: a new developer can post every kind of document after make seed.
func TestEveryPostingHasAnAccount(t *testing.T) {
	for _, posting := range mappings.Postings {
		if devMappings[posting.Key] == "" {
			t.Errorf("%s %s has no account in the dev chart", posting.Module, posting.Key)
		}
	}
}
