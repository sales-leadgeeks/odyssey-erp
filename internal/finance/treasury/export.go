package treasury

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"fmt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type BankFormatEncoder interface {
	Encode(batch PaymentBatch, items []PaymentBatchItem) (payload []byte, hash string, err error)
}

type CSVEncoder struct{}

// BankFormat identifies the reviewed provider-neutral format emitted by this
// encoder. The identity is checked against a company payment policy before an
// artifact is marked exported.
func (e *CSVEncoder) BankFormat() string { return "csv" }

func (e *CSVEncoder) Encode(batch PaymentBatch, items []PaymentBatchItem) ([]byte, string, error) {
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	if err := writer.Write([]string{"BatchRef", "SupplierID", "BankAccountID", "Amount", "Currency"}); err != nil {
		return nil, "", err
	}
	for _, item := range items {
		if err := shared.WriteCSVRow(writer,
			batch.ReferenceCode,
			fmt.Sprintf("%d", item.SupplierID),
			fmt.Sprintf("%d", item.BankAccountID),
			item.Amount.String(),
			batch.Currency,
		); err != nil {
			return nil, "", err
		}
	}
	writer.Flush()
	payload := buffer.Bytes()
	return payload, fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}
