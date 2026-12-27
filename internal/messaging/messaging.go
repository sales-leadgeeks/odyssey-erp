// Package messaging takes notices to the phones of the people who work here, by WhatsApp. Nothing goes out until a company has
// switched it on for its connection and chosen texts that the provider has approved, and somebody has proved their number and
// chosen the kinds of notices that they want there.
//
// A message is a row of phone_messages and a command for the provider, made together (Sender). What becomes of it comes back as
// news of the provider (Receiver) and as the end of the command (Worker). What does not arrive goes by email instead, once, if
// the person does not get it by email anyway.
package messaging

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Code is the kind of the message with which somebody proves their number.
const Code = "code"

var international = regexp.MustCompile(`^[1-9][0-9]{7,14}$`)

// normal writes a number with the code of its country and nothing else. One that begins with a zero is Indonesian.
func normal(typed string) (string, bool) {
	number := strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -().\u00a0", r) {
			return -1
		}
		return r
	}, typed)
	switch {
	case strings.HasPrefix(number, "+"):
		number = number[1:]
	case strings.HasPrefix(number, "00"):
		number = number[2:]
	case strings.HasPrefix(number, "0"):
		number = "62" + number[1:]
	}
	return number, international.MatchString(number)
}

// masked shows enough of a number for whoever has it to know it again.
func masked(number string) string {
	if len(number) < 8 {
		return "•••"
	}
	return "+" + number[:2] + "•••" + number[len(number)-3:]
}

func hashOf(userID int64, number, code string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s:%s", userID, number, code))
	return hex.EncodeToString(sum[:])
}

func at(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func orNil(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

func who(userID int64) pgtype.Int8 { return pgtype.Int8{Int64: userID, Valid: true} }

func invalid(text string) error { return shared.NewValidationError("", text) }

// thisMonth is when the month began here.
func thisMonth() pgtype.Timestamptz {
	now := time.Now().In(shared.BusinessLocation)
	return at(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, shared.BusinessLocation))
}

// sentences say what a reason of connectors.MessageFailure means for whoever looks after the connection.
var sentences = map[string]string{
	connectors.ReasonToken:     "WhatsApp tidak menerima token koneksi ini lagi, atau token itu tidak boleh mengirim. Buat token baru di Meta dan ganti rahasianya. / WhatsApp does not take the token of this connection any more, or it may not send. Make a new one at Meta, and replace the secret.",
	connectors.ReasonPayment:   "Akun WhatsApp tidak dapat membayar. Periksa cara pembayarannya di Meta. / The WhatsApp account cannot pay. Check its payment method at Meta.",
	connectors.ReasonAccount:   "Akun atau nomor pengirim diblokir atau belum siap. Lihat akunnya di Meta. / The account or the number that sends is blocked, or not ready. Look at the account at Meta.",
	connectors.ReasonLimit:     "Terlalu banyak pesan dari nomor pengirim ini untuk batasnya di Meta. / Too many messages from the number that sends for its limit at Meta.",
	connectors.ReasonPair:      "Terlalu banyak pesan kepada orang yang sama dalam waktu singkat. / Too many messages to the same person within a short time.",
	connectors.ReasonTemplate:  "Templat tidak ada lagi, dihentikan Meta, atau tidak cocok dengan isinya. Pilih templat lain. / The template is gone, was stopped by Meta, or does not fit what is filled in. Choose another one.",
	connectors.ReasonRecipient: "Nomor penerima tidak memakai WhatsApp, atau tidak dapat menerima pesan ini. / The number does not use WhatsApp, or cannot get this message.",
	connectors.ReasonStopped:   "Penerima tidak mau menerima pesan seperti ini. / The person does not want messages like this.",
	connectors.ReasonHeld:      "Meta memutuskan untuk tidak menyampaikan pesan ini. / Meta has decided not to deliver this message.",
	connectors.ReasonAsleep:    "Telepon penerima terlalu lama mati. / The phone was off for too long.",
	connectors.ReasonLate:      "Tidak dapat dikirim dalam satu jam. / It could not be sent within an hour.",
	connectors.ReasonServer:    "WhatsApp tidak menjawab atau sedang terganggu. / WhatsApp did not answer, or did not work.",
	connectors.ReasonUnclear:   "Tidak ada jawaban, jadi tidak diketahui apakah pesan terkirim. Tidak dikirim lagi. / There was no answer, so it is not known whether it was sent. It is not sent again.",
	connectors.ReasonOff:       "Pengiriman lewat WhatsApp dimatikan sebelum pesan ini berangkat. / Messages by WhatsApp were switched off before this one went.",
	connectors.ReasonWithdrawn: "Nomor atau akses penerima berubah sebelum pesan ini berangkat. / The number of the person, or where they work, changed before this one went.",
	connectors.ReasonOther:     "WhatsApp menolaknya. / WhatsApp has refused it.",
}

func sentence(reason string) string {
	if text := sentences[reason]; text != "" {
		return text
	}
	return sentences[connectors.ReasonOther]
}
