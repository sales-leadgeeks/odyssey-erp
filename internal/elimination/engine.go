package elimination

import "github.com/odyssey-erp/odyssey-erp/internal/fx"

// ComputeElimination says what two balances have in common: the smaller of the two, when
// one is a debit and the other a credit. Two on the same side have nothing to eliminate.
func ComputeElimination(source, target fx.Decimal) SimulationSummary {
	summary := SimulationSummary{SourceBalance: source, TargetBalance: target}
	zero := fx.Decimal{}
	if source.Cmp(zero)*target.Cmp(zero) >= 0 {
		return summary
	}
	summary.Eliminated = magnitude(source)
	if other := magnitude(target); other.Cmp(summary.Eliminated) < 0 {
		summary.Eliminated = other
	}
	return summary
}

func magnitude(d fx.Decimal) fx.Decimal {
	if zero := (fx.Decimal{}); d.Cmp(zero) < 0 {
		return zero.Sub(d)
	}
	return d
}
