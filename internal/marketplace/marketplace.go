// Package marketplace connects shops: what they sell becomes sales orders, and they are told what is on its way and what
// can still be sold. Every direction is a switch of its own for each connection, and all of them are off until somebody
// turns them on. It is part of the release profile full only.
//
// A notice of a shop only stores the order as it was then (Receiver). Everything else is worked out anew by a task of the
// worker, every few minutes (Worker): from what is stored here and from what the shop says when it is asked. So it does
// not matter which notices come twice, in which order, or not at all once an order is known, nor where a run was
// interrupted.
package marketplace

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// The states of an order of a shop.
const (
	Waiting   = "WAITING"   // nothing was made of it yet
	Imported  = "IMPORTED"  // there is a sales order
	Problem   = "PROBLEM"   // somebody has to do something, before there is a sales order or after
	Cancelled = "CANCELLED" // at the shop, and here if there was anything
	Skipped   = "SKIPPED"   // left out, by somebody or for a reason that is given with it
)

// say puts a text together in both languages, as "Indonesian / English". What is put in twice is the same in both.
func say(indonesian, english string, args ...any) string {
	for i, arg := range args {
		if text, ok := arg.(string); ok {
			args[i] = strings.Join(strings.Fields(strings.ReplaceAll(text, " / ", "/")), " ") // which divides the languages, or the sentences
		}
	}
	return fmt.Sprintf(indonesian, args...) + " / " + fmt.Sprintf(english, args...)
}

// amount writes money as the pages do: IDR 1.250,00.
func amount(currency string, value fx.Decimal) string {
	text, sign := value.Round(2).String(), ""
	if text[0] == '-' {
		text, sign = text[1:], "-"
	}
	point := strings.IndexByte(text, '.')
	text = text[:point] + "," + text[point+1:point+3]
	for i := point - 3; i > 0; i -= 3 {
		text = text[:i] + "." + text[i:]
	}
	return currency + " " + sign + text
}

func at(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func atOrNever(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return at(*t)
}

// number reads an amount that was checked when the order was read.
func number(text string) fx.Decimal {
	value, _ := fx.ParseDecimal(text)
	return value
}

func written(value any) []byte {
	text, _ := json.Marshal(value) // of structs of texts, numbers and times
	return text
}
