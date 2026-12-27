package sales

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/products"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
)

type Service struct {
	Customers  *customers.Service
	Quotations *quotations.Service
	Orders     *orders.Service
	Products   *products.Service
	pool       *pgxpool.Pool
	lists      *prices.Lists
}

// ByLists makes quotations and orders use the price lists of their company.
func (s *Service) ByLists() {
	s.lists = prices.NewLists(s.pool)
	s.Quotations.ByLists(s.pool)
	s.Orders.ByLists(s.pool)
}

func NewService(pool *pgxpool.Pool) *Service {
	// Repositories
	custRepo := customers.NewRepository(pool)
	quoteRepo := quotations.NewRepository(pool)
	orderRepo := orders.NewRepository(pool)
	prodRepo := products.NewRepository(pool)

	// Services
	custSvc := customers.NewService(custRepo)
	prodSvc := products.NewService(prodRepo)
	quoteSvc := quotations.NewService(quoteRepo, custRepo)
	orderSvc := orders.NewService(orderRepo, custRepo, quoteRepo)

	return &Service{
		Customers:  custSvc,
		Quotations: quoteSvc,
		Orders:     orderSvc,
		Products:   prodSvc,
		pool:       pool,
	}
}
