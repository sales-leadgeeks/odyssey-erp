package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Settings is what a company has said about its connection. It implements connectors.MessageSettings, whose page shows it.
type Settings struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	senders Senders
	base    string
}

// NewSettings returns the settings. baseURL is the address of this program on the internet.
func NewSettings(pool *pgxpool.Pool, senders Senders, baseURL string) *Settings {
	return &Settings{pool: pool, queries: sqlc.New(pool), senders: senders, base: strings.TrimRight(baseURL, "/")}
}

var _ connectors.MessageSettings = (*Settings)(nil)

const (
	byEmail = "-" // what is chosen for a kind that does not go to phones
	divides = "|" // the name of a template from its language
)

// TemplateRow is a text of the provider.
type TemplateRow struct {
	Name, Language, Category, Status, Body string
	Problem                                string // why it can carry neither notices nor codes
}

// Option is something to choose.
type Option struct{ Value, Label string }

// Choice is what a kind is said with.
type Choice struct {
	Group, Kind, Name, Value string
	Private                  bool // it goes by email unless something is chosen
}

// MessageRow is a message and what has become of it.
type MessageRow struct {
	sqlc.LatestMessagesRow
	What, Why string
}

// Trouble is why messages have failed.
type Trouble struct {
	Text     string
	Messages int64
	Code     int32
}

// View is what the page of the connection shows. What somebody can change is as they typed it.
type View struct {
	On                          bool
	MonthLimit                  string
	CheckedAt, NewsAt, AskedAt  *time.Time
	Word, WordProblem           string // that the provider needs to check our address
	Number, NumberName, Quality string
	Trouble                     string // why the provider could not be asked
	NoAddress                   bool
	Templates                   []TemplateRow
	Notices, Codes              []Option
	Choices                     []Choice
	Lost                        []string // chosen, and not to be used
	Used, Billed                int64
	Full                        bool
	Troubles                    []Trouble
	Messages                    []MessageRow
}

func kindNames() map[string]string {
	names := map[string]string{Code: "Kode untuk nomor baru / Code for a new number", notifications.Morning: "Setiap pagi, semuanya bersama / Every morning, all together"}
	for _, group := range notifications.Kinds {
		for _, kind := range group.Kinds {
			names[kind.Type] = kind.Name
		}
	}
	return names
}

// Show implements connectors.MessageSettings.
func (s *Settings) Show(ctx context.Context, companyID, connectionID int64, manages bool, typed url.Values) (any, error) {
	view := View{NoAddress: s.base == ""}
	row, err := s.queries.MessagingSettings(ctx, sqlc.MessagingSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		row.MonthLimit = 1000
	} else if err != nil {
		return nil, fmt.Errorf("messaging: read settings: %w", err)
	}
	view.On, view.MonthLimit, view.CheckedAt, view.NewsAt, view.AskedAt, view.Trouble = row.SwitchedOn, strconv.Itoa(int(row.MonthLimit)), orNil(row.AddressCheckedAt), orNil(row.NewsAt), orNil(row.AskedAt), row.Trouble
	view.Number, view.NumberName, view.Quality = row.NumberShown, row.NumberName, row.NumberQuality
	if manages {
		sender, err := s.senders.Sender(ctx, companyID, connectionID)
		if err == nil {
			view.Word, err = sender.CallbackWord()
		}
		if err != nil {
			view.WordProblem = shared.UserMessage(err)
		}
	}
	templates, err := s.templates(ctx, companyID, connectionID)
	if err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(templates)) {
		t := templates[key]
		one := TemplateRow{Name: t.Name, Language: t.Language, Category: t.Category, Status: t.Status, Body: t.Body}
		option := Option{t.Name + divides + t.Language, t.Name + " (" + t.Language + ")"}
		notice, code := unfit(t, false, s.base), unfit(t, true, s.base)
		switch {
		case notice == "":
			view.Notices = append(view.Notices, option)
		case code == "":
			view.Codes = append(view.Codes, option)
		case t.Category == "AUTHENTICATION":
			one.Problem = code
		default:
			one.Problem = notice
		}
		view.Templates = append(view.Templates, one)
	}
	if err := s.choices(ctx, companyID, connectionID, templates, typed, &view); err != nil {
		return nil, err
	}
	if typed != nil {
		view.On, view.MonthLimit = typed.Get("on") != "", typed.Get("month_limit")
	}
	return view, s.traffic(ctx, companyID, connectionID, int64(row.MonthLimit), &view)
}

func (s *Settings) choices(ctx context.Context, companyID, connectionID int64, templates map[string]connectors.MessageTemplate, typed url.Values, view *View) error {
	rows, err := s.queries.MessageChoices(ctx, sqlc.MessageChoicesParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return fmt.Errorf("messaging: read choices: %w", err)
	}
	chosen := map[string]string{}
	for _, row := range rows {
		value := row.Template + divides + row.Language
		if row.Template == "" {
			value = byEmail
		} else if why := unfit(templates[value], row.Kind == Code, s.base); why != "" {
			view.Lost = append(view.Lost, notifications.AddToBoth(why, " ("+row.Template+", "+row.Language+")"))
		}
		chosen[row.Kind] = value
	}
	names := kindNames()
	add := func(group, kind, name string) {
		value := chosen[kind]
		if typed != nil {
			value = typed.Get("template:" + kind)
		}
		view.Choices = append(view.Choices, Choice{group, kind, name, value, notifications.Private(kind)})
	}
	add("", Code, names[Code])
	add("", "", "Semua jenis lain / All other kinds")
	add("", notifications.Morning, names[notifications.Morning])
	for _, group := range notifications.Kinds {
		for _, kind := range group.Kinds {
			if notifications.ToPhones(kind.Type) {
				add(group.Name, kind.Type, kind.Name)
			}
		}
	}
	return nil
}

func (s *Settings) traffic(ctx context.Context, companyID, connectionID, limit int64, view *View) error {
	usage, err := s.queries.SenderUsage(ctx, sqlc.SenderUsageParams{ConnectionID: connectionID, CompanyID: companyID, Since: thisMonth()})
	if err != nil {
		return fmt.Errorf("messaging: count messages: %w", err)
	}
	for _, one := range usage {
		view.Used, view.Billed = view.Used+one.Messages, view.Billed+one.Billed
	}
	view.Full = view.Used >= limit
	troubles, err := s.queries.MessageTroubles(ctx, sqlc.MessageTroublesParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return fmt.Errorf("messaging: read troubles: %w", err)
	}
	for _, one := range troubles {
		view.Troubles = append(view.Troubles, Trouble{sentence(one.Reason), one.Messages, one.Code})
	}
	latest, err := s.queries.LatestMessages(ctx, sqlc.LatestMessagesParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return fmt.Errorf("messaging: read messages: %w", err)
	}
	names := kindNames()
	for _, one := range latest {
		row := MessageRow{LatestMessagesRow: one, What: names[one.Kind]}
		if one.State == "FAILED" {
			row.Why = sentence(one.Reason)
		}
		view.Messages = append(view.Messages, row)
	}
	return nil
}

// templates returns the texts by name and language, with their state now.
func (s *Settings) templates(ctx context.Context, companyID, connectionID int64) (map[string]connectors.MessageTemplate, error) {
	rows, err := s.queries.MessageTemplates(ctx, sqlc.MessageTemplatesParams{ConnectionID: connectionID, CompanyID: companyID})
	if err != nil {
		return nil, fmt.Errorf("messaging: read templates: %w", err)
	}
	found := map[string]connectors.MessageTemplate{}
	for _, row := range rows {
		var t connectors.MessageTemplate
		if err := json.Unmarshal(row.Content, &t); err != nil {
			return nil, fmt.Errorf("messaging: read template %s: %w", row.Name, err)
		}
		t.Status = row.Status // news may be more recent than the text
		found[row.Name+divides+row.Language] = t
	}
	return found, nil
}

// Save implements connectors.MessageSettings.
func (s *Settings) Save(ctx context.Context, companyID, actorID, connectionID int64, form url.Values) error {
	on := form.Get("on") != ""
	limit, err := strconv.ParseInt(strings.TrimSpace(form.Get("month_limit")), 10, 32)
	if err != nil || limit < 0 || limit > 1_000_000 {
		return invalid("Batas per bulan: 0 sampai 1000000 pesan / Limit for a month: 0 to 1000000 messages")
	}
	templates, err := s.templates(ctx, companyID, connectionID)
	if err != nil {
		return err
	}
	var view View
	if err := s.choices(ctx, companyID, connectionID, templates, form, &view); err != nil {
		return err
	}
	said := map[string]string{}
	for _, choice := range view.Choices {
		if choice.Value == "" {
			continue
		}
		if choice.Value == byEmail && choice.Kind != Code && choice.Kind != "" {
			said[choice.Kind] = ""
			continue
		}
		t, exists := templates[choice.Value]
		if !exists {
			return invalid("Templat ini tidak ada lagi; ambil daftarnya lagi / This template is not there any more; fetch the list again")
		}
		if why := unfit(t, choice.Kind == Code, s.base); why != "" && on { // switching off is always possible
			return invalid(notifications.AddToBoth(why, " ("+t.Name+", "+t.Language+")"))
		} else if why != "" {
			continue
		}
		said[choice.Kind] = choice.Value
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if err := q.OpenMessagingSettings(ctx, sqlc.OpenMessagingSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return fmt.Errorf("messaging: open settings: %w", err)
		}
		was, err := q.LockMessagingSettings(ctx, sqlc.LockMessagingSettingsParams{ConnectionID: connectionID, CompanyID: companyID})
		if err != nil {
			return err
		}
		switch {
		case !on:
		case !was.AddressCheckedAt.Valid:
			return invalid("Meta belum memeriksa alamat notifikasi. Tanpa itu tidak ada yang tahu pesan mana yang gagal, atau siapa yang menulis STOP / Meta has not checked the notification address yet. Without that nobody knows which messages have failed, or who has written STOP")
		case said[Code] == "":
			return invalid("Pilih templat untuk kode; tanpa kode tidak ada yang dapat memakai nomornya / Choose a template for the code; without a code nobody can use their number")
		case len(said) == 1:
			return invalid("Pilih templat untuk kabar / Choose a template for the notices")
		}
		if err := q.SaveMessagingSettings(ctx, sqlc.SaveMessagingSettingsParams{SwitchedOn: on, MonthLimit: int32(limit), ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return fmt.Errorf("messaging: save settings: %w", err)
		}
		var kinds []string
		for _, choice := range view.Choices {
			kinds = append(kinds, choice.Kind)
		}
		if err := q.ForgetMessageChoices(ctx, sqlc.ForgetMessageChoicesParams{ConnectionID: connectionID, CompanyID: companyID, Kinds: kinds}); err != nil {
			return fmt.Errorf("messaging: replace choices: %w", err)
		}
		for kind, value := range said {
			name, language, _ := strings.Cut(value, divides)
			if err := q.SaveMessageChoice(ctx, sqlc.SaveMessageChoiceParams{Kind: kind, Template: name, Language: language, ConnectionID: connectionID, CompanyID: companyID}); err != nil {
				return fmt.Errorf("messaging: save a choice: %w", err)
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "messaging", Entity: "connection", EntityID: strconv.FormatInt(connectionID, 10), Meta: map[string]any{
			"on": on, "on_before": was.SwitchedOn, "month_limit": limit, "month_limit_before": was.MonthLimit, "templates": said}})
	})
}

// Fetch implements connectors.MessageSettings: it asks the provider for its number and its templates now.
func (s *Settings) Fetch(ctx context.Context, companyID, connectionID int64) error {
	return ask(ctx, s.pool, s.senders, companyID, connectionID)
}

// trouble is what the provider has said instead of an answer. It is stored for the page.
type trouble struct{ error }

func (t trouble) Unwrap() error { return t.error }

func isTrouble(err error) bool {
	var t trouble
	return errors.As(err, &t)
}

func ask(ctx context.Context, pool *pgxpool.Pool, senders Senders, companyID, connectionID int64) error {
	q := sqlc.New(pool)
	if err := q.OpenMessagingSettings(ctx, sqlc.OpenMessagingSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return fmt.Errorf("messaging: open settings: %w", err)
	}
	sender, err := senders.Sender(ctx, companyID, connectionID)
	if err != nil {
		return err
	}
	number, err := sender.Number(ctx)
	var templates []connectors.MessageTemplate
	if err == nil {
		templates, err = sender.Templates(ctx)
	}
	if err != nil {
		text := err.Error()
		var refused *connectors.MessageFailure
		if errors.As(err, &refused) {
			text = sentence(refused.Reason)
		} else if known := shared.UserMessage(err); known != "" {
			text = known
		}
		if failed := q.SenderNotAsked(ctx, sqlc.SenderNotAskedParams{Trouble: text, ConnectionID: connectionID, CompanyID: companyID}); failed != nil {
			return failed
		}
		return trouble{shared.NewValidationError("", text)}
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := q.WithTx(tx)
		if err := q.SenderAsked(ctx, sqlc.SenderAskedParams{NumberShown: number.Shown, NumberName: number.Name, NumberQuality: number.Quality, ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return err
		}
		for _, t := range templates {
			content, err := json.Marshal(t)
			if err != nil {
				return err
			}
			if err := q.SaveMessageTemplate(ctx, sqlc.SaveMessageTemplateParams{Name: t.Name, Language: t.Language, Status: t.Status, Content: content, ConnectionID: connectionID, CompanyID: companyID}); err != nil {
				return fmt.Errorf("messaging: store template %s: %w", t.Name, err)
			}
		}
		if err := q.MessageTemplatesGone(ctx, sqlc.MessageTemplatesGoneParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return err
		}
		return q.ForgetMessageTemplates(ctx, sqlc.ForgetMessageTemplatesParams{ConnectionID: connectionID, CompanyID: companyID})
	})
}
