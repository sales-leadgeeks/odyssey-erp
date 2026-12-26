package fixedassets

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

func TestMonthlyDepreciation(t *testing.T) {
	for _, tt := range []struct {
		name              string
		cost, residual    string
		life              int64
		accumulated, want string
	}{
		{"straight line", "12000", "0", 12, "0", "1000.00"},
		{"residual value", "12000", "1200", 12, "0", "900.00"},
		{"final month capped", "12000", "0", 12, "11500", "500.00"},
		{"fully depreciated", "12000", "0", 12, "12000", "0"},
		{"invalid life", "12000", "0", 0, "0", "0"},
		{"residual equals cost", "12000", "12000", 12, "0", "0"},
		{"in cents", "100", "0", 3, "0", "33.33"},
		{"the last month takes the cent that is left", "100", "0", 3, "66.66", "33.34"},
		{"and gives one back", "200", "0", 3, "133.34", "66.66"},
		{"less than half a cent a month", "0.30", "0", 120, "0", "0.01"},
		{"from an earlier system", "12000", "0", 12, "100", "1000"},
	} {
		got := monthlyDepreciation(fx.MustDecimal(tt.cost), fx.MustDecimal(tt.residual), tt.life, fx.MustDecimal(tt.accumulated))
		if got.Cmp(fx.MustDecimal(tt.want)) != 0 {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
	// Every life ends after as many months as it has, with nothing left.
	for _, cost := range []string{"100", "999.99", "123456789.01", "77.77", "33333.33"} {
		for _, life := range []int64{3, 7, 48, 60, 96, 240} {
			total, months := fx.Decimal{}, int64(0)
			for amount := monthlyDepreciation(fx.MustDecimal(cost), fx.Decimal{}, life, total); !amount.IsZero(); amount = monthlyDepreciation(fx.MustDecimal(cost), fx.Decimal{}, life, total) {
				total, months = total.Add(amount), months+1
			}
			if total.Cmp(fx.MustDecimal(cost)) != 0 || months != life {
				t.Errorf("%s over %d months: %s in %d months", cost, life, total, months)
			}
		}
	}
}

// Account ids used by the disposal line tests.
const (
	accAsset int64 = 10 + iota
	accAccum
	accCash
	accGain
	accLoss
)

var allAccounts = disposalAccounts{Asset: accAsset, Accumulated: accAccum, Cash: accCash, Gain: accGain, Loss: accLoss}

type wantLine struct {
	account       int64
	debit, credit int64 // cents
}

func toCents(v float64) int64 { return int64(math.Round(v * 100)) }

func TestDisposalLines(t *testing.T) {
	tests := []struct {
		name                        string
		cost, accumulated, proceeds int64
		acc                         disposalAccounts
		want                        []wantLine
		wantErr                     error
	}{
		{
			name: "gain", cost: 100000, accumulated: 60000, proceeds: 50000, acc: allAccounts,
			want: []wantLine{{accAccum, 60000, 0}, {accAsset, 0, 100000}, {accCash, 50000, 0}, {accGain, 0, 10000}},
		},
		{
			name: "loss", cost: 100000, accumulated: 60000, proceeds: 30000, acc: allAccounts,
			want: []wantLine{{accAccum, 60000, 0}, {accAsset, 0, 100000}, {accCash, 30000, 0}, {accLoss, 10000, 0}},
		},
		{
			name: "zero difference", cost: 100000, accumulated: 60000, proceeds: 40000, acc: allAccounts,
			want: []wantLine{{accAccum, 60000, 0}, {accAsset, 0, 100000}, {accCash, 40000, 0}},
		},
		{
			name: "zero proceeds scrapped", cost: 100000, accumulated: 60000, proceeds: 0, acc: allAccounts,
			want: []wantLine{{accAccum, 60000, 0}, {accAsset, 0, 100000}, {accLoss, 40000, 0}},
		},
		{
			name: "fully depreciated scrapped", cost: 100000, accumulated: 100000, proceeds: 0,
			acc:  disposalAccounts{Asset: accAsset, Accumulated: accAccum},
			want: []wantLine{{accAccum, 100000, 0}, {accAsset, 0, 100000}},
		},
		{
			name: "fully depreciated sold", cost: 100000, accumulated: 100000, proceeds: 2500, acc: allAccounts,
			want: []wantLine{{accAccum, 100000, 0}, {accAsset, 0, 100000}, {accCash, 2500, 0}, {accGain, 0, 2500}},
		},
		{
			name: "not depreciated at all", cost: 100000, accumulated: 0, proceeds: 90000, acc: allAccounts,
			want: []wantLine{{accAsset, 0, 100000}, {accCash, 90000, 0}, {accLoss, 10000, 0}},
		},
		{
			name: "awkward amounts gain", cost: 100010, accumulated: 33337, proceeds: 70001, acc: allAccounts,
			want: []wantLine{{accAccum, 33337, 0}, {accAsset, 0, 100010}, {accCash, 70001, 0}, {accGain, 0, 3328}},
		},
		{
			name: "awkward amounts loss", cost: 3, accumulated: 1, proceeds: 1, acc: allAccounts,
			want: []wantLine{{accAccum, 1, 0}, {accAsset, 0, 3}, {accCash, 1, 0}, {accLoss, 1, 0}},
		},
		{
			name: "missing cash account", cost: 100000, accumulated: 60000, proceeds: 40000,
			acc:     disposalAccounts{Asset: accAsset, Accumulated: accAccum, Gain: accGain, Loss: accLoss},
			wantErr: ErrCashAccountRequired,
		},
		{
			name: "missing gain account", cost: 100000, accumulated: 60000, proceeds: 50000,
			acc:     disposalAccounts{Asset: accAsset, Accumulated: accAccum, Cash: accCash, Loss: accLoss},
			wantErr: ErrGainAccountRequired,
		},
		{
			name: "missing loss account", cost: 100000, accumulated: 60000, proceeds: 30000,
			acc:     disposalAccounts{Asset: accAsset, Accumulated: accAccum, Cash: accCash, Gain: accGain},
			wantErr: ErrLossAccountRequired,
		},
		{
			name: "missing loss account when scrapped", cost: 100000, accumulated: 0, proceeds: 0,
			acc:     disposalAccounts{Asset: accAsset, Accumulated: accAccum},
			wantErr: ErrLossAccountRequired,
		},
		{
			name: "negative proceeds", cost: 100000, accumulated: 0, proceeds: -1, acc: allAccounts,
			wantErr: ErrInvalidDisposalInput,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, err := disposalLines(tt.cost, tt.accumulated, tt.proceeds, tt.acc)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if lines != nil {
					t.Fatalf("lines = %v, want nil on error", lines)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(lines) != len(tt.want) {
				t.Fatalf("got %d lines %+v, want %d", len(lines), lines, len(tt.want))
			}
			var debit, credit int64
			for i, line := range lines {
				got := wantLine{line.AccountID, toCents(line.Debit), toCents(line.Credit)}
				if got != tt.want[i] {
					t.Fatalf("line %d = %+v, want %+v", i, got, tt.want[i])
				}
				if got.debit == 0 && got.credit == 0 {
					t.Fatalf("line %d has zero amount", i)
				}
				debit += got.debit
				credit += got.credit
			}
			if debit != credit {
				t.Fatalf("debit cents %d != credit cents %d", debit, credit)
			}
			input := journals.PostingInput{
				CompanyID:    1,
				PeriodID:     1,
				Date:         time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC),
				SourceModule: sourceModuleDisposal,
				SourceID:     disposalSourceID(1),
				Lines:        lines,
			}
			if err := input.Validate(); err != nil {
				t.Fatalf("PostingInput.Validate rejected lines: %v", err)
			}
		})
	}
}

func TestParseCents(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{in: "700.005", wantErr: true},
		{in: "700.5", want: 70050},
		{in: "700.50", want: 70050},
		{in: "0", want: 0},
		{in: "0.00", want: 0},
		{in: "1000.10", want: 100010},
		{in: "0.01", want: 1},
		{in: " 12.34 ", want: 1234},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "+1", wantErr: true},
		{in: "1e3", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "1.", wantErr: true},
		{in: ".5", wantErr: true},
		{in: "1.2.3", wantErr: true},
		{in: "1,000.00", wantErr: true},
		{in: "99999999999999999999", wantErr: true},
		{in: "999999999999.99", want: 99999999999999},
		{in: "1000000000000.00", wantErr: true},
		{in: "1000000000000", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseCents(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidAmount) {
					t.Fatalf("ParseCents(%q) = %d, %v; want ErrInvalidAmount", tt.in, got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("ParseCents(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestFormatCents(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{{0, "0.00"}, {1, "0.01"}, {70050, "700.50"}, {100010, "1000.10"}}
	for _, tt := range tests {
		if got := formatCents(tt.in); got != tt.want {
			t.Fatalf("formatCents(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestDisposalPayloadIsExactJSON(t *testing.T) {
	b, err := json.Marshal(disposalPayload{AssetID: 7, Date: "2026-11-13T00:00:00Z", Proceeds: json.Number(formatCents(70001))})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"asset_id":7,"date":"2026-11-13T00:00:00Z","proceeds":700.01}`
	if string(b) != want {
		t.Fatalf("payload = %s, want %s", b, want)
	}
}

func TestDisposeValidatesInputBeforeDatabase(t *testing.T) {
	valid := DisposeInput{CompanyID: 1, AssetID: 2, Date: time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC), ProceedsCents: 0, ActorID: 3}
	tests := []struct {
		name   string
		mutate func(*DisposeInput)
	}{
		{"zero company", func(in *DisposeInput) { in.CompanyID = 0 }},
		{"negative company", func(in *DisposeInput) { in.CompanyID = -1 }},
		{"zero asset", func(in *DisposeInput) { in.AssetID = 0 }},
		{"zero actor", func(in *DisposeInput) { in.ActorID = 0 }},
		{"negative proceeds", func(in *DisposeInput) { in.ProceedsCents = -1 }},
		{"zero date", func(in *DisposeInput) { in.Date = time.Time{} }},
	}
	svc := NewService(nil, nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := valid
			tt.mutate(&in)
			if err := svc.Dispose(context.Background(), in); !errors.Is(err, ErrInvalidDisposalInput) {
				t.Fatalf("err = %v, want ErrInvalidDisposalInput", err)
			}
		})
	}
	t.Run("valid input reaches configuration check", func(t *testing.T) {
		err := svc.Dispose(context.Background(), valid)
		if err == nil || errors.Is(err, ErrInvalidDisposalInput) {
			t.Fatalf("err = %v, want not-configured error", err)
		}
	})
}

type fakeGuard struct{ err error }

func (g fakeGuard) EnsurePeriodOpenForPosting(context.Context, int64, []int64) error { return g.err }

func TestEnsurePeriodOpenMapsGuardErrors(t *testing.T) {
	other := errors.New("boom")
	tests := []struct {
		name  string
		guard journals.PeriodGuard
		want  error
	}{
		{"no guard", nil, nil},
		{"open", fakeGuard{}, nil},
		{"hard closed", fakeGuard{err: closepkg.ErrPeriodHardClosed}, shared.ErrPeriodLocked},
		{"no close period row", fakeGuard{err: pgx.ErrNoRows}, ErrNoOpenPeriod},
		{"other error", fakeGuard{err: other}, other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewService(nil, nil)
			if tt.guard != nil {
				if got := svc.WithPeriodGuard(tt.guard); got != svc {
					t.Fatal("WithPeriodGuard must return the same service")
				}
			}
			err := svc.ensurePeriodOpen(context.Background(), 1, 5)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestDisposalSourceIDIsDeterministic(t *testing.T) {
	want := uuid.NewSHA1(uuid.Nil, []byte("asset-disposal:42"))
	if got := disposalSourceID(42); got != want {
		t.Fatalf("source id = %s, want %s", got, want)
	}
}
