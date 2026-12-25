package shared

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgxmock "github.com/pashagolub/pgxmock/v4"
)

func TestAuditTimeArgZeroIsNil(t *testing.T) {
	if got := auditTimeArg(time.Time{}); got != nil {
		t.Fatalf("zero time must be NULL so the database clock applies, got %v", got)
	}
	now := time.Date(2026, 5, 4, 1, 2, 3, 0, time.UTC)
	if got := auditTimeArg(now); got != now {
		t.Fatalf("explicit time must pass through, got %v", got)
	}
}

// TestAnEventHasTheCompanyOfItsRecord, else that of the request.
func TestAnEventHasTheCompanyOfItsRecord(t *testing.T) {
	sess := &Session{ID: "s"}
	sess.SetUser("7")
	sess.Set("company_id", "3")
	request := ContextWithSession(context.Background(), sess)
	for name, test := range map[string]struct {
		ctx  context.Context
		log  AuditLog
		want any
	}{
		"its own":          {request, AuditLog{CompanyID: 5, Meta: map[string]any{"company_id": int64(4)}}, int64(5)},
		"in its details":   {request, AuditLog{Meta: map[string]any{"company_id": int64(4)}}, int64(4)},
		"of the request":   {request, AuditLog{}, int64(3)},
		"of the document":  {WithAuditCompany(request, 7), AuditLog{}, int64(7)},
		"of every company": {WithAuditCompany(request, NoCompany), AuditLog{}, nil},
		"of nobody":        {request, AuditLog{CompanyID: NoCompany, Meta: map[string]any{"company_id": int64(4)}}, nil},
		"background":       {context.Background(), AuditLog{}, nil},
		"background, said": {context.Background(), AuditLog{Meta: map[string]any{"company_id": 6}}, int64(6)},
	} {
		if got := test.log.company(test.ctx); got != test.want {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
}

func TestRecordTxPassesNilTimeWhenUnset(t *testing.T) {
	db, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.ExpectBegin()
	db.ExpectExec("INSERT INTO audit_logs").WithArgs(int64(7), "A", "e", "1", pgxmock.AnyArg(), nil, nil).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	db.ExpectRollback()
	tx, err := db.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := (&AuditLogger{}).RecordTx(context.Background(), tx, AuditLog{ActorID: 7, Action: "A", Entity: "e", EntityID: "1"}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	db.ExpectBegin()
	at := time.Date(2026, 5, 4, 1, 2, 3, 0, time.UTC)
	db.ExpectExec("INSERT INTO audit_logs").WithArgs(int64(7), "A", "e", "1", pgxmock.AnyArg(), at, nil).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	db.ExpectRollback()
	tx, _ = db.Begin(context.Background())
	if err := (&AuditLogger{}).RecordTx(context.Background(), tx, AuditLog{ActorID: 7, Action: "A", Entity: "e", EntityID: "1", At: at}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestRecordTxStoresDatabaseClock runs against a localhost
// database only (skipped otherwise) and rolls back.
func TestRecordTxStoresDatabaseClock(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required")
	}
	if u, err := url.Parse(dsn); err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		t.Skip("PG_DSN is not a localhost URL; refusing to run")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// audit_logs.actor_id is NOT NULL and references users, so use a real user.
	var actor int64
	if err := tx.QueryRow(ctx, `SELECT id FROM users ORDER BY id LIMIT 1`).Scan(&actor); err != nil {
		t.Skip("no users in the database")
	}
	if err := (&AuditLogger{}).RecordTx(ctx, tx, AuditLog{ActorID: actor, Action: "TEST_AUDIT_TIME", Entity: "test", EntityID: "1"}); err != nil {
		t.Fatal(err)
	}
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT occurred_at FROM audit_logs WHERE action='TEST_AUDIT_TIME' ORDER BY id DESC LIMIT 1`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at.Year() < 2026 {
		t.Fatalf("occurred_at=%s, want the database clock", at)
	}
}
