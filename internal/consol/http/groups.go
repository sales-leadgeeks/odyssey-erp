package http

import (
	"context"
	"errors"
	"net/http"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// GroupLister lists the groups of the companies in which a user works.
type GroupLister interface {
	Groups(ctx context.Context, companies []int64, current int64) ([]consol.Group, error)
}

// SetGroups lets the pages offer the groups to choose from.
func (h *Handler) SetGroups(lister GroupLister) {
	h.groups = lister
	if h.bs != nil {
		h.bs.groups = lister
	}
	if h.pl != nil {
		h.pl.groups = lister
	}
}

// groupsOf returns what the user can choose. The page works without the list.
func groupsOf(r *http.Request, lister GroupLister) []consol.Group {
	if lister == nil {
		return nil
	}
	scope := mdshared.ScopeFrom(r.Context())
	groups, err := lister.Groups(r.Context(), scope.Companies, scope.CompanyID)
	if err != nil {
		return nil
	}
	return groups
}

// message says why there is no statement.
func message(err error) string {
	var rates *consol.MissingRatesError
	if errors.As(err, &rates) {
		return rates.UserMessage()
	}
	return shared.UserSafeMessage(err)
}
