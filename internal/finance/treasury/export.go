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

// Encode writes one line for each account that gets money, with the invoices that it pays.
func (e *CSVEncoder) Encode(batch PaymentBatch, items []PaymentBatchItem) ([]byte, string, error) {
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	if err := writer.Write([]string{"Reference", "Beneficiary", "Bank", "BankCode", "AccountNumber", "Amount", "Currency", "Invoices"}); err != nil {
		return nil, "", err
	}
	var accounts []int64
	paid := map[int64]PaymentBatchItem{}
	for _, item := range items {
		line, known := paid[item.BankAccountID]
		if !known {
			accounts = append(accounts, item.BankAccountID)
			paid[item.BankAccountID] = item
			continue
		}
		total, err := line.Amount.Add(item.Amount)
		if err != nil {
			return nil, "", err
		}
		line.Amount, line.Invoice = total, line.Invoice+" "+item.Invoice
		paid[item.BankAccountID] = line
	}
	for _, id := range accounts {
		line := paid[id]
		if line.AccountNumber == "" {
			return nil, "", fmt.Errorf("treasury: bank account %d has no number", id)
		}
		if err := shared.WriteCSVRow(writer, batch.ReferenceCode, line.Holder, line.BankName, line.RoutingNumber, line.AccountNumber, line.Amount.Short(), batch.Currency, line.Invoice); err != nil {
			return nil, "", err
		}
	}
	writer.Flush()
	payload := buffer.Bytes()
	return payload, fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}
