package users

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

type stubRepository struct {
	users []User
	err   error
}

func (s stubRepository) ListUsers(context.Context) ([]User, error) { return s.users, s.err }

func (s stubRepository) WithCreateTx(context.Context, func(context.Context, CreateUserTx) error) error {
	return errors.New("not implemented")
}

func TestServiceListUsers(t *testing.T) {
	expected := []User{{ID: 1, Email: "user@example.com"}}
	result, err := NewService(stubRepository{users: expected}).ListUsers(context.Background())
	if err != nil || len(result) != 1 || result[0].Email != expected[0].Email {
		t.Fatalf("ListUsers() = %#v, %v", result, err)
	}
}

func TestServiceListUsersReturnsRepositoryError(t *testing.T) {
	expected := errors.New("database unavailable")
	_, err := NewService(stubRepository{err: expected}).ListUsers(context.Background())
	if !errors.Is(err, expected) {
		t.Fatalf("ListUsers() error = %v, want %v", err, expected)
	}
}

// --- CreateUser fakes ---

type roleAssignment struct{ userID, roleID int64 }
type companyGrant struct{ companyID, userID, roleID int64 }

// txWrites is what a transaction wrote.
type txWrites struct {
	users  []NewUserRecord
	roles  []roleAssignment
	grants []companyGrant
	audits []shared.AuditLog
}

// fakeCreateRepo stages writes per transaction and publishes them to
// committed only when the callback returns nil.
type fakeCreateRepo struct {
	roles      map[int64]RoleInfo
	takenEmail map[string]bool
	getRoleErr error
	insertErr  error
	assignErr  error
	grantErr   error
	auditErr   error
	txCount    int
	committed  txWrites
}

func newFakeCreateRepo() *fakeCreateRepo {
	return &fakeCreateRepo{
		roles: map[int64]RoleInfo{
			1: {ID: 1, Name: "clerk", Permissions: []string{"sales.view", "Sales.Edit"}},
			2: {ID: 2, Name: "admin", Permissions: []string{"sales.view", "users.edit", "permissions.assign"}},
			3: {ID: 3, Name: "empty"},
		},
		takenEmail: map[string]bool{"taken@example.com": true},
	}
}

func (r *fakeCreateRepo) ListUsers(context.Context) ([]User, error) { return nil, nil }

func (r *fakeCreateRepo) WithCreateTx(ctx context.Context, fn func(context.Context, CreateUserTx) error) error {
	r.txCount++
	tx := &fakeCreateTx{repo: r}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	w := tx.staged
	r.committed.users = append(r.committed.users, w.users...)
	r.committed.roles = append(r.committed.roles, w.roles...)
	r.committed.grants = append(r.committed.grants, w.grants...)
	r.committed.audits = append(r.committed.audits, w.audits...)
	return nil
}

type fakeCreateTx struct {
	repo   *fakeCreateRepo
	staged txWrites
}

func (t *fakeCreateTx) GetRole(_ context.Context, id int64) (RoleInfo, error) {
	if t.repo.getRoleErr != nil {
		return RoleInfo{}, t.repo.getRoleErr
	}
	role, ok := t.repo.roles[id]
	if !ok {
		return RoleInfo{}, ErrRoleNotFound
	}
	return role, nil
}

func (t *fakeCreateTx) InsertUser(_ context.Context, rec NewUserRecord) (int64, error) {
	if t.repo.insertErr != nil {
		return 0, t.repo.insertErr
	}
	if t.repo.takenEmail[rec.Email] {
		return 0, ErrEmailTaken
	}
	t.staged.users = append(t.staged.users, rec)
	return 42, nil
}

func (t *fakeCreateTx) AssignRole(_ context.Context, userID, roleID int64) error {
	if t.repo.assignErr != nil {
		return t.repo.assignErr
	}
	t.staged.roles = append(t.staged.roles, roleAssignment{userID, roleID})
	return nil
}

func (t *fakeCreateTx) GrantCompanyAccess(_ context.Context, companyID, userID, roleID int64) error {
	if t.repo.grantErr != nil {
		return t.repo.grantErr
	}
	t.staged.grants = append(t.staged.grants, companyGrant{companyID, userID, roleID})
	return nil
}

func (t *fakeCreateTx) RecordAudit(_ context.Context, log shared.AuditLog) error {
	if t.repo.auditErr != nil {
		return t.repo.auditErr
	}
	t.staged.audits = append(t.staged.audits, log)
	return nil
}

const validPassword = "correct horse battery"

func validInput() CreateUserInput {
	return CreateUserInput{
		Name:             "  Jane Doe ",
		Email:            "  Jane.Doe@Example.com ",
		Password:         validPassword,
		RoleID:           1,
		CompanyID:        7,
		ActorID:          5,
		ActorPermissions: []string{"SALES.VIEW", "sales.edit", "users.edit"},
	}
}

func TestCreateUserValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*CreateUserInput)
		field  string
	}{
		{"name missing", func(in *CreateUserInput) { in.Name = "" }, "name"},
		{"name blank", func(in *CreateUserInput) { in.Name = "   " }, "name"},
		{"name too long", func(in *CreateUserInput) { in.Name = strings.Repeat("a", maxNameChars+1) }, "name"},
		{"email missing", func(in *CreateUserInput) { in.Email = " " }, "email"},
		{"email without at", func(in *CreateUserInput) { in.Email = "jane.example.com" }, "email"},
		{"email with display name", func(in *CreateUserInput) { in.Email = "Jane <jane@example.com>" }, "email"},
		{"email with inner space", func(in *CreateUserInput) { in.Email = "jane doe@example.com" }, "email"},
		{"email too long", func(in *CreateUserInput) { in.Email = strings.Repeat("a", 250) + "@example.com" }, "email"},
		{"password empty", func(in *CreateUserInput) { in.Password = "" }, "password"},
		{"password 11 chars", func(in *CreateUserInput) { in.Password = "abcdefghijk" }, "password"},
		{"password 12 bytes but 6 chars", func(in *CreateUserInput) { in.Password = strings.Repeat("é", 6) }, "password"},
		{"password over 72 bytes", func(in *CreateUserInput) { in.Password = strings.Repeat("a", 73) }, "password"},
		{"password 37 multibyte chars is 74 bytes", func(in *CreateUserInput) { in.Password = strings.Repeat("é", 37) }, "password"},
		{"role missing", func(in *CreateUserInput) { in.RoleID = 0 }, "role_id"},
		{"company missing", func(in *CreateUserInput) { in.CompanyID = 0 }, "company_id"},
		{"actor missing", func(in *CreateUserInput) { in.ActorID = 0 }, "actor_id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeCreateRepo()
			in := validInput()
			tc.mutate(&in)
			_, err := NewService(repo).CreateUser(context.Background(), in)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
			var verr *ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("err = %T, want *ValidationError", err)
			}
			if _, ok := verr.Fields[tc.field]; !ok {
				t.Fatalf("fields = %v, want key %q", verr.Fields, tc.field)
			}
			if repo.txCount != 0 {
				t.Fatalf("transaction opened on invalid input")
			}
			if strings.Contains(err.Error(), in.Password) && in.Password != "" {
				t.Fatalf("error message leaks password: %v", err)
			}
		})
	}
}

func TestCreateUserPasswordBoundaries(t *testing.T) {
	tests := []struct {
		name     string
		password string
		ok       bool
	}{
		{"exactly 12 chars", "abcdefghijkl", true},
		{"exactly 72 bytes", strings.Repeat("a", 72), true},
		{"12 multibyte chars within 72 bytes", strings.Repeat("é", 12), true},
		{"73 bytes", strings.Repeat("a", 73), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			in.Password = tc.password
			_, err := NewService(newFakeCreateRepo()).CreateUser(context.Background(), in)
			if tc.ok && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if !tc.ok && !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestCreateUserSuccessWritesEverythingInOneTx(t *testing.T) {
	repo := newFakeCreateRepo()
	in := validInput()
	user, err := NewService(repo).CreateUser(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateUser() error = %v", err)
	}
	if repo.txCount != 1 {
		t.Fatalf("txCount = %d, want 1", repo.txCount)
	}
	// Email is trimmed but not lowercased (login matches exactly).
	if user.ID != 42 || user.Email != "Jane.Doe@Example.com" || user.Name != "Jane Doe" || !user.IsActive {
		t.Fatalf("user = %#v", user)
	}

	c := repo.committed
	if len(c.users) != 1 {
		t.Fatalf("users written = %d, want 1", len(c.users))
	}
	rec := c.users[0]
	if rec.Email != "Jane.Doe@Example.com" || rec.Name != "Jane Doe" {
		t.Fatalf("stored record = %+v", rec)
	}
	if rec.PasswordHash == "" || rec.PasswordHash == in.Password || strings.Contains(rec.PasswordHash, in.Password) {
		t.Fatalf("password hash looks like plaintext: %q", rec.PasswordHash)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(rec.PasswordHash), []byte(in.Password)); err != nil {
		t.Fatalf("stored hash does not verify: %v", err)
	}
	if cost, err := bcrypt.Cost([]byte(rec.PasswordHash)); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("bcrypt cost = %d, %v; want %d", cost, err, bcrypt.DefaultCost)
	}

	if len(c.roles) != 1 || c.roles[0] != (roleAssignment{42, 1}) {
		t.Fatalf("role assignments = %+v", c.roles)
	}
	if len(c.grants) != 1 || c.grants[0] != (companyGrant{7, 42, 1}) {
		t.Fatalf("company grants = %+v, want only the creator's company", c.grants)
	}
	if len(c.audits) != 1 {
		t.Fatalf("audits = %d, want 1", len(c.audits))
	}
	a := c.audits[0]
	if a.Action != "users.create" || a.Entity != "user" || a.EntityID != "42" || a.ActorID != 5 {
		t.Fatalf("audit = %+v", a)
	}
	if a.Meta["role_id"] != int64(1) || a.Meta["company_id"] != int64(7) {
		t.Fatalf("audit meta = %v", a.Meta)
	}
	for k, v := range a.Meta {
		s, _ := v.(string)
		if strings.Contains(strings.ToLower(k), "password") || strings.Contains(strings.ToLower(k), "hash") ||
			s == in.Password || s == rec.PasswordHash {
			t.Fatalf("audit meta leaks secret: %s=%v", k, v)
		}
	}
}

func TestCreateUserFailuresCommitNothing(t *testing.T) {
	dbErr := errors.New("db down")
	tests := []struct {
		name    string
		setup   func(*fakeCreateRepo, *CreateUserInput)
		wantErr error
	}{
		{"duplicate email", func(_ *fakeCreateRepo, in *CreateUserInput) { in.Email = " taken@example.com " }, ErrEmailTaken},
		{"role not found", func(_ *fakeCreateRepo, in *CreateUserInput) { in.RoleID = 99 }, ErrRoleNotFound},
		{"role escalation refused", func(_ *fakeCreateRepo, in *CreateUserInput) { in.RoleID = 2 }, ErrRoleNotAssignable},
		{"actor without permissions refused", func(_ *fakeCreateRepo, in *CreateUserInput) { in.ActorPermissions = nil }, ErrRoleNotAssignable},
		{"role load error", func(r *fakeCreateRepo, _ *CreateUserInput) { r.getRoleErr = dbErr }, dbErr},
		{"insert error", func(r *fakeCreateRepo, _ *CreateUserInput) { r.insertErr = dbErr }, dbErr},
		{"assign error", func(r *fakeCreateRepo, _ *CreateUserInput) { r.assignErr = dbErr }, dbErr},
		{"grant error", func(r *fakeCreateRepo, _ *CreateUserInput) { r.grantErr = dbErr }, dbErr},
		{"audit error", func(r *fakeCreateRepo, _ *CreateUserInput) { r.auditErr = dbErr }, dbErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeCreateRepo()
			in := validInput()
			tc.setup(repo, &in)
			user, err := NewService(repo).CreateUser(context.Background(), in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if user != (User{}) {
				t.Fatalf("user = %#v, want zero", user)
			}
			c := repo.committed
			if len(c.users)+len(c.roles)+len(c.grants)+len(c.audits) != 0 {
				t.Fatalf("committed writes on failure: %+v", c)
			}
		})
	}
}

func TestCreateUserRoleSubsetCaseInsensitive(t *testing.T) {
	tests := []struct {
		name  string
		actor []string
		role  int64
	}{
		{"exact subset different case", []string{"Sales.View", "SALES.EDIT"}, 1},
		{"superset", []string{"sales.view", "sales.edit", "users.edit", "permissions.assign"}, 2},
		{"role without permissions", nil, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeCreateRepo()
			in := validInput()
			in.ActorPermissions = tc.actor
			in.RoleID = tc.role
			if _, err := NewService(repo).CreateUser(context.Background(), in); err != nil {
				t.Fatalf("CreateUser() error = %v", err)
			}
			if len(repo.committed.roles) != 1 || repo.committed.roles[0].roleID != tc.role {
				t.Fatalf("role assignments = %+v", repo.committed.roles)
			}
		})
	}
}

func TestCanAssignRole(t *testing.T) {
	if !CanAssignRole([]string{"A.B"}, []string{"a.b"}) {
		t.Fatal("case-insensitive subset should be assignable")
	}
	if CanAssignRole([]string{"a.b"}, []string{"a.b", "c.d"}) {
		t.Fatal("missing permission must not be assignable")
	}
}

// --- repository tx adapter ---

type fakeQueries struct {
	createErr   error
	getRoleErr  error
	gotCreate   sqlc.CreateUserParams
	gotGrant    sqlc.GrantCompanyAssignmentParams
	gotAssign   sqlc.AssignRoleToUserParams
	permissions []sqlc.Permission
}

func (q *fakeQueries) GetRole(_ context.Context, id int64) (sqlc.Role, error) {
	if q.getRoleErr != nil {
		return sqlc.Role{}, q.getRoleErr
	}
	return sqlc.Role{ID: id, Name: "clerk"}, nil
}

func (q *fakeQueries) ListRolePermissions(context.Context, int64) ([]sqlc.Permission, error) {
	return q.permissions, nil
}

func (q *fakeQueries) CreateUser(_ context.Context, arg sqlc.CreateUserParams) (int64, error) {
	q.gotCreate = arg
	if q.createErr != nil {
		return 0, q.createErr
	}
	return 9, nil
}

func (q *fakeQueries) AssignRoleToUser(_ context.Context, arg sqlc.AssignRoleToUserParams) error {
	q.gotAssign = arg
	return nil
}

func (q *fakeQueries) GrantCompanyAssignment(_ context.Context, arg sqlc.GrantCompanyAssignmentParams) error {
	q.gotGrant = arg
	return nil
}

type fakeAuditor struct{ logs []shared.AuditLog }

func (a *fakeAuditor) RecordTx(_ context.Context, _ pgx.Tx, log shared.AuditLog) error {
	a.logs = append(a.logs, log)
	return nil
}

func TestCreateTxInsertUserMapsErrors(t *testing.T) {
	other := errors.New("boom")
	tests := []struct {
		name    string
		err     error
		wantErr error
		wantID  int64
	}{
		{"success", nil, nil, 9},
		{"no rows means duplicate email", pgx.ErrNoRows, ErrEmailTaken, 0},
		{"other error passes through", other, other, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeQueries{createErr: tc.err}
			id, err := (&createTx{q: q}).InsertUser(context.Background(), NewUserRecord{Email: "a@b.co", Name: "A", PasswordHash: "h"})
			if !errors.Is(err, tc.wantErr) || id != tc.wantID {
				t.Fatalf("InsertUser() = %d, %v; want %d, %v", id, err, tc.wantID, tc.wantErr)
			}
			if q.gotCreate != (sqlc.CreateUserParams{Email: "a@b.co", Name: "A", PasswordHash: "h"}) {
				t.Fatalf("params = %+v", q.gotCreate)
			}
		})
	}
}

func TestCreateTxGetRole(t *testing.T) {
	q := &fakeQueries{permissions: []sqlc.Permission{{Name: "sales.view"}, {Name: "sales.edit"}}}
	role, err := (&createTx{q: q}).GetRole(context.Background(), 3)
	if err != nil || role.ID != 3 || role.Name != "clerk" || strings.Join(role.Permissions, ",") != "sales.view,sales.edit" {
		t.Fatalf("GetRole() = %+v, %v", role, err)
	}
	q.getRoleErr = pgx.ErrNoRows
	if _, err := (&createTx{q: q}).GetRole(context.Background(), 3); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("GetRole() missing role err = %v, want ErrRoleNotFound", err)
	}
}

func TestCreateTxWritesAndAudit(t *testing.T) {
	q := &fakeQueries{}
	aud := &fakeAuditor{}
	tx := &createTx{q: q, audit: aud}
	ctx := context.Background()
	if err := tx.AssignRole(ctx, 9, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.GrantCompanyAccess(ctx, 7, 9, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.RecordAudit(ctx, shared.AuditLog{Action: AuditActionCreate}); err != nil {
		t.Fatal(err)
	}
	if q.gotAssign != (sqlc.AssignRoleToUserParams{UserID: 9, RoleID: 1}) {
		t.Fatalf("assign = %+v", q.gotAssign)
	}
	if q.gotGrant != (sqlc.GrantCompanyAssignmentParams{CompanyID: 7, UserID: 9, RoleID: 1}) {
		t.Fatalf("grant = %+v", q.gotGrant)
	}
	if len(aud.logs) != 1 || aud.logs[0].Action != AuditActionCreate {
		t.Fatalf("audit logs = %+v", aud.logs)
	}
	if err := (&createTx{q: q}).RecordAudit(ctx, shared.AuditLog{}); err == nil {
		t.Fatal("RecordAudit without auditor should fail")
	}
}

func TestCreateUserRejectsGlobalRoles(t *testing.T) {
	tests := []struct {
		name    string
		global  []string
		actor   []string
		roleID  int64
		wantErr error
	}{
		{"zero-permission global role", []string{"empty"}, nil, 3, ErrRoleNotAssignable},
		{"full-permission global role with full actor", []string{"admin"}, []string{"sales.view", "users.edit", "permissions.assign"}, 2, ErrRoleNotAssignable},
		{"case and space insensitive", []string{"  EMPTY "}, nil, 3, ErrRoleNotAssignable},
		{"non-global role still works", []string{"admin"}, []string{"sales.view", "sales.edit"}, 1, nil},
		{"no global roles configured", nil, nil, 3, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeCreateRepo()
			in := validInput()
			in.ActorPermissions = tc.actor
			in.RoleID = tc.roleID
			_, err := NewService(repo, tc.global...).CreateUser(context.Background(), in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateUser() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && (len(repo.committed.users) != 0 || len(repo.committed.roles) != 0) {
				t.Fatalf("rejected create committed writes: %+v", repo.committed)
			}
		})
	}
}
