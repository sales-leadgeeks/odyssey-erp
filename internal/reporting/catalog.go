package reporting

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// DatasetDefinition represents a certified, safe-to-query dataset.
type DatasetDefinition struct {
	ID          uuid.UUID
	Key         string
	Version     int
	SourceTable string
	Fields      map[string]DatasetField
}

type DatasetField struct {
	Name           string
	Type           string
	Classification string
	IsDimension    bool
	IsMeasure      bool
}

// DatasetRecord is the persistence-neutral dataset metadata needed by the
// catalog. Database null wrappers and generated row types stay in the
// repository implementation.
type DatasetRecord struct {
	ID      uuid.UUID
	Key     string
	Version int
}

type DatasetFieldRecord struct {
	Name           string
	Type           string
	Classification string
	IsDimension    bool
	IsMeasure      bool
}

// CatalogRepository is the persistence boundary used by Catalog.
type CatalogRepository interface {
	GetDataset(ctx context.Context, companyID int64, key string, version int) (DatasetRecord, error)
	ListDatasetFields(ctx context.Context, datasetID uuid.UUID) ([]DatasetFieldRecord, error)
}

// IsDimensionAllowed checks if a dimension is registered.
func (d *DatasetDefinition) IsDimensionAllowed(name string) bool {
	f, ok := d.Fields[name]
	return ok && f.IsDimension
}

// IsMeasureAllowed checks if a measure is registered.
func (d *DatasetDefinition) IsMeasureAllowed(name string) bool {
	f, ok := d.Fields[name]
	return ok && f.IsMeasure
}

// IsFieldAllowed checks if a field exists for filtering.
func (d *DatasetDefinition) IsFieldAllowed(name string) bool {
	_, ok := d.Fields[name]
	return ok
}

// Catalog manages the registration and lookup of datasets.
type Catalog struct {
	repo CatalogRepository
}

func NewCatalog(repo CatalogRepository) *Catalog {
	return &Catalog{repo: repo}
}

// GetDataset loads a dataset definition from the database.
func (c *Catalog) GetDataset(ctx context.Context, companyID int64, key string, version int) (*DatasetDefinition, error) {
	row, err := c.repo.GetDataset(ctx, companyID, key, version)
	if err != nil {
		return nil, fmt.Errorf("failed to get dataset: %w", err)
	}

	fieldsRow, err := c.repo.ListDatasetFields(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to list dataset fields: %w", err)
	}

	fields := make(map[string]DatasetField)
	for _, f := range fieldsRow {
		fields[f.Name] = DatasetField(f)
	}

	// Assuming the source table is statically mapped by the dataset key or stored in a column
	// We'll map 'finance_analytics' to the real view name
	sourceTable := mapSourceTable(key)

	return &DatasetDefinition{
		ID:          row.ID,
		Key:         row.Key,
		Version:     row.Version,
		SourceTable: sourceTable,
		Fields:      fields,
	}, nil
}

func mapSourceTable(key string) string {
	switch key {
	case "finance_analytics":
		return "analytics_finance_cube"
	default:
		return "" // nothing can be compiled for it
	}
}
