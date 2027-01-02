package tax

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrInvalidInput  = errors.New("tax: invalid input")
	ErrConfiguration = errors.New("tax: reviewed configuration is incomplete")
	// ErrOfAdvance leaves the VAT of an advance to the advance, or the ledger would say something else.
	ErrOfAdvance      = errors.New("tax: record belongs to an advance")
	ErrPeriodLocked   = errors.New("tax: period is locked")
	ErrReconciliation = errors.New("tax: ledger does not reconcile to the general ledger")
	// ErrNotPosted says that a document needs no tax record any more, because it
	// has been voided since.
	ErrNotPosted = errors.New("tax: source document is not posted")
	// ErrUnrecorded refuses to lock a period with documents that have no tax record.
	ErrUnrecorded = errors.New("tax: posted documents have no tax record")
	ErrUnsettled  = errors.New("tax: paid settlements are not booked")
	// ErrNoNumber refuses to lock a period with output invoices whose number Coretax has not given yet.
	ErrNoNumber      = errors.New("tax: output invoices have no number")
	ErrPeriodNotOver = errors.New("tax: period is not over")
	ErrNotIssued     = errors.New("tax: document is cancelled or replaced")
	// ErrStands refuses to take back the tax of a document whose journal stays.
	ErrStands        = errors.New("tax: the document itself is not voided")
	ErrNoReplacement = errors.New("tax: the replacing document is not one of the company")
	// ErrNotRecordedYet refuses to void a document of another month whose tax has no record.
	ErrNotRecordedYet = errors.New("tax: document has no tax record yet")
	// ErrStillRecording says that the worker goes on with a long list.
	ErrStillRecording = errors.New("tax: sales at the till are still being recorded")
)

func init() {
	shared.RegisterUserSafeMessage(ErrPeriodLocked, "The tax period of this document is locked, so it cannot be voided or changed. Correct it with a credit or debit note in an open period.")
	shared.RegisterUserSafeMessage(ErrOfAdvance, "Catatan PPN ini milik uang muka; ubah pada uang mukanya: batalkan pemakaiannya, catat pengembaliannya, atau balik pembayarannya / This VAT record belongs to an advance; change it there: take its use back, record that it was paid back, or reverse the payment")
	shared.RegisterUserSafeMessage(ErrConfiguration, "The tax settings are not complete: tax numbers of both parties, tax code, account and, for sales, a number range.")
	shared.RegisterUserSafeMessage(ErrUnrecorded, "Ada dokumen tanpa catatan pajak pada periode ini; lihat daftarnya di atas dan lengkapi pengaturannya / This period has documents without a tax record; see the list above and complete the settings they need")
	shared.RegisterUserSafeMessage(ErrNoNumber, "Ada faktur keluaran yang belum punya nomor dari Coretax; masukkan nomornya di halaman faktur pajak Coretax / Output invoices have no number from Coretax yet; enter them on the page of tax invoices for Coretax")
	shared.RegisterUserSafeMessage(ErrUnsettled, "Ada pembayaran yang sudah keluar melalui penyedia tetapi belum dibukukan; selesaikan dahulu di operasi pembayaran / Money that left through a provider has not been booked yet; deal with it under payment operations first")
	shared.RegisterUserSafeMessage(ErrPeriodNotOver, "Periode ini belum berakhir / This period is not over yet")
	shared.RegisterUserSafeMessage(ErrStillRecording, "Dokumen lain sudah dicatat; penjualan kasir masih dicatat di latar belakang. Lihat lagi beberapa menit lagi. / Other documents are recorded; sales at the till are still being recorded in the background. Look again in a few minutes.")
	shared.RegisterUserSafeMessage(ErrNotIssued, "Dokumen pajak ini sudah dibatalkan atau diganti / This tax document has been cancelled or replaced already")
	shared.RegisterUserSafeMessage(ErrStands, "Dokumennya sendiri belum dibatalkan, jadi pajaknya tetap ada di buku besar. Batalkan dokumennya, dan catatan pajaknya ikut; atau buat nota kredit atau debit / The document itself is not voided, so its tax stays in the ledger. Void the document, and its tax record goes with it; or write a credit or debit note")
	shared.RegisterUserSafeMessage(ErrNoReplacement, "Dokumen pajak pengganti ini tidak ada / There is no such replacing tax document")
	shared.RegisterUserSafeMessage(ErrNotRecordedYet, "Dokumen ini dari bulan lain dan pajaknya belum tercatat. Lengkapi yang kurang, seperti nomor pajak kedua pihak (lihat daftar di halaman pajak), tunggu sampai tercatat, lalu batalkan / This document is of another month and its tax is not recorded yet. Complete what is missing, such as the tax numbers of both parties (see the list on the tax page), wait until it is recorded, and void it then")
	shared.RegisterUserSafeMessage(ErrReconciliation, "The tax ledger does not agree with the general ledger.")
}

type Money int64

type PeriodStatus string

const (
	PeriodOpen   PeriodStatus = "OPEN"
	PeriodLocked PeriodStatus = "LOCKED"
)

type Document struct {
	ID, CompanyID, PeriodID, SourceID, RuleVersionID int64
	SourceType, SourceNumber, Kind, Direction        string
	TaxNumber, CounterpartyName, CounterpartyTaxID   string
	IssueDate                                        time.Time
	TaxableBase, VATAmount, GrossAmount              Money
	Sign                                             int
	Status                                           string
	Voided                                           bool // the document it is of; only for the list
}

// OfAdvance says whether it follows an advance, and is changed there.
func (d Document) OfAdvance() bool { return ofAdvance(d.SourceType) }

func ofAdvance(sourceType string) bool { return strings.Contains(sourceType, "_ADVANCE") }

type Withholding struct {
	ID, CompanyID, PeriodID, APInvoiceID int64
	APPaymentID                          *int64
	Article, Code, SupplierTaxID         string
	RecognitionDate                      time.Time
	TaxableBase, Amount                  Money
}

type RecapLine struct {
	Category, AccountCode, AccountName string
	DocumentCount                      int
	TaxableBase, TaxAmount, GLAmount   Money
	Difference                         Money
	Other                              Money // movements of the account that no document made
}

type Period struct {
	ID, CompanyID, AccountingPeriodID int64
	Name                              string
	Status                            PeriodStatus
	StartDate, EndDate                time.Time
}
type PostedSource struct {
	Type string
	ID   int64
}
type PendingCapture struct {
	ID, SourceID, ActorID int64
	CompanyID             int64 // of the document, 0 when it has none
	SourceType            string
}

type ExportSchema struct {
	ID                                  int64
	Kind, Version, MediaType, Body      string
	OfficialSourceURL, OfficialChecksum string
	EffectiveFrom                       time.Time
	XMLDeclaration                      string
	IncludeSignElement                  bool
}

type ExportRecord struct {
	TaxNumber, DocumentNumber, CounterpartyName, CounterpartyTaxID string
	IssueDate                                                      time.Time
	TaxableBase, TaxAmount                                         Money
	Sign                                                           int
}

type ExportResult struct {
	ID, Count                int64
	Content, MediaType, Hash string
	SchemaVersion            string
	TaxableBase, TaxAmount   Money
}

type Store interface {
	// A document of another company is ErrNotPosted.
	CaptureARInvoice(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureARCreditNote(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureAPInvoice(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureAPDebitNote(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureTicket(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureRefund(ctx context.Context, companyID, id, actorID int64) (Document, error)
	CaptureAdvance(ctx context.Context, companyID int64, side string, id, actorID int64) (Document, error)
	CaptureAdvanceUse(ctx context.Context, companyID int64, side string, id, actorID int64) (Document, error)
	QueueTickets(ctx context.Context, companyID, periodID, actorID int64) error
	CorrectVoided(ctx context.Context, companyID int64) error
	RetailSales(ctx context.Context, companyID, periodID int64) ([]RetailDay, error)
	CaptureAPPayment(ctx context.Context, companyID, id, actorID int64) ([]Withholding, error)
	CancelDocument(ctx context.Context, companyID, documentID, actorID int64, reason string) error
	// CancelSource cancels what was recorded for a document, on the transaction
	// that voids it. Nothing recorded is nothing to do.
	CancelSource(ctx context.Context, tx pgx.Tx, sourceType string, sourceID, actorID int64, reason string) error
	// CancelPayment takes back what was withheld with a payment, on a day.
	CancelPayment(ctx context.Context, tx pgx.Tx, paymentID int64, day time.Time) error
	// OutstandingCaptures lists the posted documents of a company that still
	// have no tax document.
	OutstandingCaptures(ctx context.Context, companyID int64) ([]OutstandingCapture, error)
	ReplaceDocument(ctx context.Context, companyID, originalID, replacementID, actorID int64, reason string) error
	ListDocuments(context.Context, int64, int64) ([]Document, error)
	ListPeriods(context.Context, int64) ([]Period, error)
	ListPostedSources(context.Context, int64, int64) ([]PostedSource, error)
	Recap(context.Context, int64, int64) ([]RecapLine, error)
	LockPeriod(context.Context, int64, int64, int64) error
	LoadExport(context.Context, int64, int64, string) (ExportSchema, []ExportRecord, error)
	RecordExport(context.Context, int64, int64, int64, string, int, Money, Money, int64) (int64, error)
	PendingCaptures(context.Context, int) ([]PendingCapture, error)
	CompleteCapture(context.Context, int64) error
	FailCapture(context.Context, int64, error) error
}

// OutstandingCapture is a posted document without a tax document. Problem is
// empty until somebody has tried to make one.
type OutstandingCapture struct {
	SourceType, Number string
	Since              time.Time
	Problem            string
}

type SchemaValidator interface {
	Validate(schema ExportSchema, payload []byte) error
}
