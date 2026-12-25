package suppliers

// Supplier represents a supplier entity
// Note: database schema does not have created_at/updated_at columns
type Supplier struct {
	ID       int64  `json:"id"`
	Code     string `json:"code"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	TaxID    string `json:"tax_id"` // digits, or nothing if nobody has asked for it yet
	IsActive bool   `json:"is_active"`

	ForEveryone bool `json:"-"` // new suppliers only: every company uses it
}
