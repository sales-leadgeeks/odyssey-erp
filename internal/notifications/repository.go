package notifications

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type DB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type Repository struct{ db DB }

func NewRepository(db DB) *Repository { return &Repository{db: db} }

func (r *Repository) Create(ctx context.Context, n Notification) (Notification, error) {
	if r == nil || r.db == nil {
		return Notification{}, errors.New("notifications: repository not configured")
	}
	var dedupeKey any
	if n.DedupeKey != "" {
		dedupeKey = n.DedupeKey
	}
	err := r.db.QueryRow(ctx, `INSERT INTO notifications (recipient_id, dedupe_key, type, title, body, url)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (recipient_id, type, dedupe_key) WHERE dedupe_key IS NOT NULL
		DO UPDATE SET dedupe_key = EXCLUDED.dedupe_key
		RETURNING id, recipient_id, COALESCE(dedupe_key, ''), type, title, body, url, read_at, created_at, updated_at`,
		n.RecipientID, dedupeKey, n.Type, n.Title, n.Body, n.URL).Scan(
		&n.ID, &n.RecipientID, &n.DedupeKey, &n.Type, &n.Title, &n.Body, &n.URL, &n.ReadAt, &n.CreatedAt, &n.UpdatedAt)
	return n, err
}

func (r *Repository) ListRecent(ctx context.Context, recipientID int64, limit int) ([]Notification, error) {
	return r.List(ctx, recipientID, "", 0, limit)
}

// List returns the notices of somebody, the newest first: all of them, or those that are UNREAD or READ, and with an id
// those that are older than that one.
func (r *Repository) List(ctx context.Context, recipientID int64, state string, before int64, limit int) ([]Notification, error) {
	rows, err := r.db.Query(ctx, `SELECT n.id, n.recipient_id, COALESCE(n.dedupe_key, ''), n.type, n.title, n.body, n.url, n.read_at, n.created_at, n.updated_at
		FROM notifications n WHERE n.recipient_id=$1 AND ($3='' OR (n.read_at IS NULL)=($3='UNREAD'))
			AND ($4::bigint=0 OR (n.created_at,n.id)<(SELECT b.created_at,b.id FROM notifications b WHERE b.id=$4 AND b.recipient_id=$1))
		ORDER BY n.created_at DESC,n.id DESC LIMIT $2`, recipientID, limit, state, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Notification, 0)
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.RecipientID, &n.DedupeKey, &n.Type, &n.Title, &n.Body, &n.URL, &n.ReadAt, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		items = append(items, n)
	}
	return items, rows.Err()
}

func (r *Repository) ListUnread(ctx context.Context, recipientID int64, limit int) ([]Notification, error) {
	return r.List(ctx, recipientID, "UNREAD", 0, limit)
}

func (r *Repository) UnreadCount(ctx context.Context, recipientID int64) (int64, error) {
	var count int64
	err := r.db.QueryRow(ctx, `SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND read_at IS NULL`, recipientID).Scan(&count)
	return count, err
}

func (r *Repository) MarkRead(ctx context.Context, recipientID, id int64, at time.Time) (bool, error) {
	tag, err := r.db.Exec(ctx, `UPDATE notifications SET read_at=$3, updated_at=$3
		WHERE id=$1 AND recipient_id=$2 AND read_at IS NULL`, id, recipientID, at)
	return tag.RowsAffected() > 0, err
}

func (r *Repository) MarkAllRead(ctx context.Context, recipientID int64, at time.Time) (int64, error) {
	tag, err := r.db.Exec(ctx, `UPDATE notifications SET read_at=$2, updated_at=$2
		WHERE recipient_id=$1 AND read_at IS NULL`, recipientID, at)
	return tag.RowsAffected(), err
}

func (r *Repository) Channels(ctx context.Context, recipientID int64, notificationType string) (Channels, error) {
	channels := Channels{InApp: true, Email: true, SMS: false, WhatsApp: false}
	err := r.db.QueryRow(ctx, `SELECT in_app_enabled, email_enabled, sms_enabled, whatsapp_enabled FROM notification_preferences
		WHERE user_id=$1 AND notification_type=$2`, recipientID, notificationType).Scan(&channels.InApp, &channels.Email, &channels.SMS, &channels.WhatsApp)
	if errors.Is(err, pgx.ErrNoRows) {
		return channels, nil
	}
	return channels, err
}

func (r *Repository) UserEmail(ctx context.Context, recipientID int64) (string, error) {
	var email string
	err := r.db.QueryRow(ctx, `SELECT email FROM users WHERE id=$1 AND is_active=TRUE`, recipientID).Scan(&email)
	return email, err
}

func (r *Repository) UserPhone(ctx context.Context, recipientID int64) (string, error) {
	var phone *string
	err := r.db.QueryRow(ctx, `SELECT phone FROM users WHERE id=$1 AND is_active=TRUE`, recipientID).Scan(&phone)
	if err != nil {
		return "", err
	}
	if phone == nil {
		return "", nil
	}
	return *phone, nil
}

// PeopleWith lists the active users who hold a permission in a company now.
func PeopleWith(ctx context.Context, db DB, companyID int64, permission string) ([]int64, error) {
	rows, err := db.Query(ctx, `SELECT DISTINCT u.id FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id AND p.name=$2
		JOIN users u ON u.id=a.user_id AND u.is_active WHERE a.company_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) ORDER BY u.id`, companyID, permission)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// CompanyToSay is the name of a company for somebody who works in others as well, and empty for anybody else.
func (r *Repository) CompanyToSay(ctx context.Context, recipientID, companyID int64) (name string, err error) {
	err = r.db.QueryRow(ctx, `SELECT COALESCE((SELECT c.name FROM companies c WHERE c.id=$2 AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id<>$2 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))),'')`, recipientID, companyID).Scan(&name)
	return name, err
}

// Told reports whether a notice has reached somebody.
func (r *Repository) Told(ctx context.Context, recipientID int64, notificationType, dedupeKey string) (told bool, err error) {
	err = r.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notices_told WHERE recipient_id=$1 AND type=$2 AND dedupe_key=$3)`, recipientID, notificationType, dedupeKey).Scan(&told)
	return told, err
}

// RememberTold notes that a notice has reached somebody.
func (r *Repository) RememberTold(ctx context.Context, recipientID int64, notificationType, dedupeKey string) error {
	_, err := r.db.Exec(ctx, `INSERT INTO notices_told(recipient_id,type,dedupe_key) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, recipientID, notificationType, dedupeKey)
	return err
}

// RememberAll notes that somebody has been told about many things at once.
func (r *Repository) RememberAll(ctx context.Context, recipientID int64, notificationType string, dedupeKeys []string) error {
	_, err := r.db.Exec(ctx, `INSERT INTO notices_told(recipient_id,type,dedupe_key) SELECT $1,$2,k FROM UNNEST($3::text[]) k ON CONFLICT DO NOTHING`, recipientID, notificationType, dedupeKeys)
	return err
}
