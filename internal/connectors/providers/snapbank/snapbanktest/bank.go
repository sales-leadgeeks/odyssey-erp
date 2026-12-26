// Package snapbanktest has a bank for tests. It checks tokens and signatures as the standard describes them, and answers
// with the statements that it is given.
package snapbanktest

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	clientKey, clientSecret, partner, channel = "client-key", "client-secret", "CORP01", "95051"
	format                                    = "2006-01-02T15:04:05-07:00"
)

// Row is a transaction of an account.
type Row struct {
	Account, Number, Remark, Type, Amount string
	At                                    time.Time
}

// Bank is an http.RoundTripper.
type Bank struct {
	mu       sync.Mutex
	key      *rsa.PrivateKey
	Rows     []Row
	PageSize int  // more rows than that come in pages
	Whole    bool // takes days, and gives rows no number, as BCA does
	Exclude  bool // leaves the rows of the last second out of the next page
	Most     int  // rows in an answer; what is left out shows only in the totals, unless Silent
	Silent   bool
	NoCode   bool              // of the answer with a token, where it is optional
	Holiday  string            // a day; whoever asks until then gets the rows of the day after as well, as at BCA
	Barred   map[string]string // accounts with the case of a 403
	Refuse   map[string]any    // code and message in place of a statement
	Status   int               // of the refusal
	Down     bool
	Asked    []string // from and to of every statement
	tokens   map[string]time.Time
	seen     map[string]bool
}

// New returns a bank with keys of its own.
func New() *Bank {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return &Bank{key: key, tokens: map[string]time.Time{}, seen: map[string]bool{}}
}

// Secret is what a customer enters. Fields replace or add to it.
func (b *Bank) Secret(fields map[string]any) string {
	private, err := x509.MarshalPKCS8PrivateKey(b.key)
	if err != nil {
		panic(err)
	}
	secret := map[string]any{"base_url": "https://bank.example/openapi", "client_key": clientKey, "client_secret": clientSecret, "partner_id": partner, "channel_id": channel,
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))}
	if b.Whole {
		secret["whole_days"] = true
	}
	for name, value := range fields {
		secret[name] = value
	}
	text, err := json.Marshal(secret)
	if err != nil {
		panic(err)
	}
	return string(text)
}

func answer(r *http.Request, status int, body any) *http.Response {
	content, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(content))), Request: r, ContentLength: int64(len(content))}
}

func refuse(r *http.Request, status int, service, code, message string) *http.Response {
	return answer(r, status, map[string]string{"responseCode": fmt.Sprintf("%d%s%s", status, service, code), "responseMessage": message})
}

// signature takes both ways of writing one.
func signature(text string) []byte {
	if raw, err := hex.DecodeString(text); err == nil {
		return raw
	}
	raw, _ := base64.StdEncoding.DecodeString(text)
	return raw
}

// RoundTrip answers a request.
func (b *Bank) RoundTrip(r *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Down {
		return nil, fmt.Errorf("connection refused")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	at, err := time.Parse(format, r.Header.Get("X-TIMESTAMP"))
	if err != nil || time.Since(at).Abs() > 5*time.Minute || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		return refuse(r, 400, "00", "01", "Invalid Field Format X-TIMESTAMP"), nil
	}
	switch r.URL.Path {
	case "/openapi/v1.0/access-token/b2b":
		digest := sha256.Sum256([]byte(r.Header.Get("X-CLIENT-KEY") + "|" + r.Header.Get("X-TIMESTAMP")))
		if r.Header.Get("X-CLIENT-KEY") != clientKey || rsa.VerifyPKCS1v15(&b.key.PublicKey, crypto.SHA256, digest[:], signature(r.Header.Get("X-SIGNATURE"))) != nil || string(body) != `{"grantType":"client_credentials"}` {
			return refuse(r, 401, "73", "00", "Unauthorized. [Signature]"), nil
		}
		token := fmt.Sprintf("token-%d", len(b.tokens)+1)
		b.tokens[token] = time.Now().Add(15 * time.Minute)
		said := map[string]string{"responseCode": "2007300", "responseMessage": "Successful", "accessToken": token, "tokenType": "Bearer", "expiresIn": "900"}
		if b.NoCode {
			delete(said, "responseCode")
		}
		return answer(r, 200, said), nil
	case "/openapi/v1.0/bank-statement":
		return b.statement(r, body), nil
	}
	return answer(r, 404, map[string]string{"fault": "no such path"}), nil
}

func (b *Bank) statement(r *http.Request, body []byte) *http.Response {
	const service = "14"
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if until, known := b.tokens[token]; !known || time.Now().After(until) {
		return refuse(r, 401, service, "01", "Invalid Token (B2B)")
	}
	hash := sha256.Sum256(body)
	mac := hmac.New(sha512.New, []byte(clientSecret))
	_, _ = fmt.Fprintf(mac, "POST:/openapi/v1.0/bank-statement:%s:%s:%s", token, hex.EncodeToString(hash[:]), r.Header.Get("X-TIMESTAMP"))
	if !hmac.Equal(mac.Sum(nil), signature(r.Header.Get("X-SIGNATURE"))) {
		return refuse(r, 401, service, "00", "Unauthorized. [Signature]")
	}
	number := r.Header.Get("X-EXTERNAL-ID")
	if number == "" || strings.Trim(number, "0123456789") != "" || b.seen[number] || r.Header.Get("X-PARTNER-ID") != partner || r.Header.Get("CHANNEL-ID") != channel {
		return refuse(r, 409, service, "00", "Conflict")
	}
	b.seen[number] = true
	if b.Refuse != nil {
		return answer(r, b.Status, b.Refuse)
	}
	var asked struct{ PartnerReferenceNo, AccountNo, FromDateTime, ToDateTime string }
	if err := json.Unmarshal(body, &asked); err != nil || asked.PartnerReferenceNo == "" {
		return refuse(r, 400, service, "02", "Invalid Mandatory Field partnerReferenceNo")
	}
	from, err1 := time.Parse(format, asked.FromDateTime)
	to, err2 := time.Parse(format, asked.ToDateTime)
	if err1 != nil || err2 != nil || to.Before(from) || to.Sub(from) > 31*24*time.Hour {
		return refuse(r, 400, service, "01", "Invalid Field Format toDateTime")
	}
	if reason, barred := b.Barred[asked.AccountNo]; barred {
		return refuse(r, 403, service, reason, "Dormant Account")
	}
	b.Asked = append(b.Asked, from.Format(time.DateOnly)+" "+to.Format(time.DateOnly))
	if b.Whole {
		if from.Hour() != 0 || to.Hour() != 0 || to.Second() != 0 {
			return refuse(r, 400, service, "01", "Invalid Field Format toDateTime")
		}
		if to.Format(time.DateOnly) == b.Holiday {
			to = to.AddDate(0, 0, 1)
		}
		to = to.AddDate(0, 0, 1).Add(-time.Second)
	}
	var rows []Row
	known := false
	for _, row := range b.Rows {
		known = known || row.Account == asked.AccountNo
		if row.Account == asked.AccountNo && !row.At.Before(from) && !row.At.After(to) && (!b.Exclude || len(b.Asked) == 1 || !row.At.Equal(to)) {
			rows = append(rows, row)
		}
	}
	if !known {
		return refuse(r, 404, service, "11", "Invalid Account")
	}
	if len(rows) == 0 {
		return refuse(r, 404, service, "01", "Transaction Not Found")
	}
	slices.SortStableFunc(rows, func(a, b Row) int { return b.At.Compare(a.At) }) // the newest first
	count := map[string]int{}
	for _, row := range rows {
		count[row.Type]++
	}
	result := map[string]any{"responseCode": "2001400", "responseMessage": "Successful", "referenceNo": "1", "partnerReferenceNo": asked.PartnerReferenceNo}
	if b.PageSize > 0 && len(rows) > b.PageSize {
		rows = rows[:b.PageSize]
		result["hasMore"], result["lastRecordDateTime"] = "Y", rows[len(rows)-1].At.Format(format)
	} else if !b.Whole {
		result["hasMore"] = "N"
	}
	if b.Most > 0 && len(rows) > b.Most {
		rows = rows[:b.Most]
	}
	if !b.Silent {
		result["totalCreditEntries"] = map[string]any{"numberOfEntries": fmt.Sprintf("%05d", count["CREDIT"])}
		result["totalDebitEntries"] = map[string]any{"numberOfEntries": count["DEBIT"]} // some send a number
		if count["DEBIT"] == 0 {
			result["totalDebitEntries"] = map[string]any{"numberOfEntries": ""}
		}
	}
	var list []map[string]any
	for _, row := range rows {
		one := map[string]any{"amount": map[string]string{"value": row.Amount, "currency": "IDR"}, "transactionDate": row.At.Format(format), "remark": row.Remark, "type": row.Type}
		if row.Number != "" {
			one["transactionId"] = row.Number
		}
		list = append(list, one)
	}
	result["detailData"] = list
	return answer(r, 200, result)
}
