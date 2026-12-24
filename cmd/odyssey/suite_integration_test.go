//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// httpSuite drives the composed application over HTTP against a real database.
type httpSuite struct {
	t      *testing.T
	pool   *pgxpool.Pool
	router http.Handler
	peer   int
	suffix string
	redis  string // address of the suite's queue
}

const suitePassword = "suite-password-1"

func newHTTPSuite(t *testing.T) *httpSuite { return newHTTPSuiteFor(t, "full") }

func newHTTPSuiteFor(t *testing.T, profile string) *httpSuite {
	router := newSweepApp(t, profile)
	pool, err := pgxpool.New(context.Background(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &httpSuite{t: t, pool: pool, router: router, suffix: fmt.Sprint(time.Now().UnixNano()), redis: os.Getenv("REDIS_ADDR")}
}

func (f *httpSuite) id(query string, args ...any) int64 {
	f.t.Helper()
	var v int64
	require.NoError(f.t, f.pool.QueryRow(context.Background(), query, args...).Scan(&v), query)
	return v
}

func (f *httpSuite) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(), query, args...)
	require.NoError(f.t, err, query)
}

func (f *httpSuite) email(name string) string { return name + "-" + f.suffix + "@example.test" }

// user creates an account that may work in company, with the permissions.
func (f *httpSuite) user(name string, company int64, permissions ...string) int64 {
	f.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(suitePassword), bcrypt.MinCost)
	require.NoError(f.t, err)
	user := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,$2,$3) RETURNING id`, f.email(name), string(hash), name)
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'suite') RETURNING id`, name+"-"+f.suffix)
	for _, p := range permissions {
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=$2`, role, p)
	}
	f.exec(`INSERT INTO user_roles(user_id,role_id,from_company) VALUES($1,$2,TRUE)`, user, role)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, user, role)
	return user
}

func (f *httpSuite) signIn(name string) *sweepClient {
	c := &sweepClient{handler: f.router, peer: &f.peer}
	c.login(f.t, f.email(name), suitePassword)
	return c
}

func (f *httpSuite) company(name string) (company, customer, supplier int64) {
	company = f.id(`INSERT INTO companies(code,name) VALUES($1,$2) RETURNING id`, name+f.suffix, name)
	staff := f.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, f.email("staff"+name))
	customer = f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$1,$2,$3) RETURNING id`, "C"+name+f.suffix, company, staff)
	supplier = f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "S"+name+f.suffix, company)
	return company, customer, supplier
}
