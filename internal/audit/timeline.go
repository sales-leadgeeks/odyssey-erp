package audit

import "time"

// TimelineFilters menampung filter dasar untuk audit timeline.
// CompanyID is the session's active company; handlers never take it from
// the request.
type TimelineFilters struct {
	CompanyID int64
	// Installation asks for the records of no company: about what every company
	// uses, or older ones that do not say whose they are.
	Installation bool
	From         time.Time
	To           time.Time
	Actor        string
	Entity       string
	Action       string
	Page         int
	PageSize     int
}

// TimelineRow mewakili satu baris audit timeline.
type TimelineRow struct {
	At        time.Time
	Actor     string
	Action    string
	Entity    string
	EntityID  string
	Period    string
	JournalNo string
}

// PagingInfo menyimpan metadata pagination sederhana.
type PagingInfo struct {
	Page     int
	HasNext  bool
	PageSize int
	PrevPage int
	NextPage int
}

// FiltersViewModel menampung nilai filter untuk template.
type FiltersViewModel struct {
	From   time.Time
	To     time.Time
	Actor  string
	Entity string
	Action string

	Installation bool
	MayChoose    bool // may see the records of the installation
}

// ViewModel menyatukan data untuk template audit timeline.
type ViewModel struct {
	Filters FiltersViewModel
	Rows    []TimelineRow
	Paging  PagingInfo
}
