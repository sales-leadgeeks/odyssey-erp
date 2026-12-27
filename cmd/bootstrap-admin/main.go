package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

func main() {
	force := flag.Bool("force", false, "set the password of an account that exists, and make it an administrator of every company")
	set := flag.String("set-password", "", "give the account with this email the password in NEW_PASSWORD, which its owner has to change; its roles stay as they are")
	reset := flag.String("reset-second-step", "", "switch off the second step of the account with this email, whose owner has lost phone and recovery codes")
	seal := flag.Bool("seal-second-steps", false, "encrypt secrets of the second step that an earlier release stored as they are; that release cannot read them afterwards")
	flag.Parse()

	dsn := strings.TrimSpace(os.Getenv("PG_DSN"))
	if *reset != "" || *seal {
		if err := secondSteps(context.Background(), dsn, strings.TrimSpace(*reset), *seal); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *set != "" {
		if err := setPassword(context.Background(), dsn, strings.TrimSpace(*set), os.Getenv("NEW_PASSWORD")); err != nil {
			log.Fatal(err)
		}
		return
	}
	email := strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_EMAIL"))
	password := strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_PASSWORD"))
	if err := validateBootstrapInput(dsn, email, password); err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	pool, err := db.New(ctx, dsn)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer pool.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		log.Fatalf("hash password: %v", err)
	}

	if err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if err := firstCompany(ctx, q, os.Getenv); err != nil {
			return err
		}
		return bootstrapAdmin(ctx, q, email, string(hash), *force)
	}); err != nil {
		log.Fatalf("bootstrap admin: %v", err)
	}
	log.Printf("administrator %s is ready", email)
}

func setPassword(ctx context.Context, dsn, email, password string) error {
	switch {
	case dsn == "":
		return errors.New("PG_DSN is required")
	case len(password) < 12 || len(password) > 72:
		return errors.New("NEW_PASSWORD has 12 to 72 characters")
	case signin.Published(password):
		return errors.New("NEW_PASSWORD stands in the documentation, so everybody knows it")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	pool, err := db.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()
	err = db.WithTx(ctx, pool, func(tx pgx.Tx) error { return signin.SetPassword(ctx, tx, email, string(hash)) })
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("there is no account %s", email)
	}
	if err == nil {
		log.Printf("%s has a new password, which has to be changed after signing in; the sessions have ended", email)
	}
	return err
}

// secondSteps does what only the operator of the server may: administrators of a
// company must not be able to take away the second step of somebody who also works
// in another.
func secondSteps(ctx context.Context, dsn, reset string, seal bool) error {
	if dsn == "" {
		return errors.New("PG_DSN is required")
	}
	pool, err := db.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()
	return db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		if reset != "" {
			if err := signin.Reset(ctx, tx, reset); err != nil {
				return fmt.Errorf("reset second step: %w", err)
			}
			log.Printf("second step of %s is off; its sessions have ended", reset)
		}
		if seal {
			vault, err := shared.NewVault()
			if err != nil {
				return err
			}
			sealed, err := signin.Seal(ctx, tx, vault)
			if err != nil {
				return fmt.Errorf("encrypt second steps: %w", err)
			}
			log.Printf("encrypted %d secrets", sealed)
		}
		return nil
	})
}

func validateBootstrapInput(dsn, email, password string) error {
	if dsn == "" {
		return errors.New("PG_DSN is required")
	}
	if email == "" || !strings.Contains(email, "@") {
		return errors.New("BOOTSTRAP_ADMIN_EMAIL must be a valid email address")
	}
	if len(password) < 12 {
		return errors.New("BOOTSTRAP_ADMIN_PASSWORD must contain at least 12 characters")
	}
	if signin.Published(password) {
		return errors.New("BOOTSTRAP_ADMIN_PASSWORD stands in the documentation, so everybody knows it")
	}
	return nil
}

// firstCompany makes the first company of an installation. Nobody can make it in the application, as nobody has a role
// without a company; the others are made there.
func firstCompany(ctx context.Context, q *sqlc.Queries, setting func(string) string) error {
	there, err := q.AnyCompany(ctx)
	if err != nil {
		return fmt.Errorf("look for companies: %w", err)
	}
	code, name := strings.TrimSpace(setting("BOOTSTRAP_COMPANY_CODE")), strings.TrimSpace(setting("BOOTSTRAP_COMPANY_NAME"))
	switch {
	case there && code != "":
		log.Println("there are companies already; BOOTSTRAP_COMPANY_CODE is not used")
		return nil
	case there:
		return nil
	case code == "" || name == "":
		log.Println("there is no company yet, so that the administrator can open nothing: run this again with BOOTSTRAP_COMPANY_CODE and BOOTSTRAP_COMPANY_NAME")
		return nil
	}
	money := strings.ToUpper(strings.TrimSpace(setting("BOOTSTRAP_COMPANY_CURRENCY")))
	if money != "" && !shared.CurrencyInUse(money) {
		return errors.New("BOOTSTRAP_COMPANY_CURRENCY has to be a currency that is in use, such as IDR")
	}
	if len([]rune(code)) > 50 || len([]rune(name)) > 200 {
		return errors.New("BOOTSTRAP_COMPANY_CODE has 50 characters at most, and BOOTSTRAP_COMPANY_NAME 200")
	}
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	company, err := q.CreateCompany(ctx, sqlc.CreateCompanyParams{Code: code, Name: name, CreatedAt: now, UpdatedAt: now, BaseCurrency: money})
	if err != nil {
		return fmt.Errorf("make the first company: %w", err)
	}
	log.Printf("the first company, %s, is made", company.Name)
	return nil
}

func bootstrapAdmin(ctx context.Context, q *sqlc.Queries, email, passwordHash string, force bool) error {
	// 1. Ensure the user exists (upsert password only if force is set)
	var userID int64
	var err error
	if force {
		userID, err = q.UpsertAdminUser(ctx, sqlc.UpsertAdminUserParams{
			Email:        email,
			PasswordHash: passwordHash,
		})
		if err != nil {
			return fmt.Errorf("upsert administrator: %w", err)
		}
		log.Println("force: administrator password was reset")
	} else {
		_, err = q.CreateAdminUser(ctx, sqlc.CreateAdminUserParams{
			Email:        email,
			PasswordHash: passwordHash,
		})
		made := err == nil
		if !made {
			log.Printf("administrator %s already exists; password unchanged (re-run with --force to reset)", email)
		}
		// Re-read existing user to get the ID for role/permission assignment
		user, err := q.AuthGetUserByEmail(ctx, email)
		if err != nil {
			return fmt.Errorf("read existing administrator: %w", err)
		}
		userID = user.ID
		if made {
			log.Printf("account %s is made", email)
		}
	}

	// 2. Upsert admin role
	role, err := q.UpsertRole(ctx, sqlc.UpsertRoleParams{
		Name:        "admin",
		Description: "Production administrator",
	})
	if err != nil {
		return fmt.Errorf("upsert admin role: %w", err)
	}

	// 3. Upsert permissions and attach to role
	for _, name := range shared.AllPermissionNames() {
		perm, err := q.CreatePermission(ctx, sqlc.CreatePermissionParams{
			Name:        name,
			Description: "Odyssey application permission",
		})
		if err != nil {
			return fmt.Errorf("upsert permission %s: %w", name, err)
		}
		if err := q.AttachPermissionToRole(ctx, sqlc.AttachPermissionToRoleParams{
			RoleID:       role.ID,
			PermissionID: perm.ID,
		}); err != nil {
			return fmt.Errorf("assign permission %s: %w", name, err)
		}
	}

	// Migrations define permissions of their own; an administrator holds those
	// too.
	if err := q.GrantAllPermissionsToRole(ctx, role.ID); err != nil {
		return fmt.Errorf("assign defined permissions: %w", err)
	}

	// 4. Assign role to user
	if err := q.AssignRoleToUser(ctx, sqlc.AssignRoleToUserParams{
		UserID: userID,
		RoleID: role.ID,
	}); err != nil {
		return fmt.Errorf("assign admin role: %w", err)
	}

	// 5. Company-wide assignments in every existing company (same rows as
	// migration 000124), so the administrator can select a company in the
	// workspace. Companies created later need their own assignment or a role
	// listed in RBAC_GLOBAL_ROLES; re-running this command grants them.
	granted, err := q.GrantCompanyWideAssignment(ctx, sqlc.GrantCompanyWideAssignmentParams{
		UserID: userID,
		RoleID: role.ID,
	})
	if err != nil {
		return fmt.Errorf("grant company assignments: %w", err)
	}
	log.Printf("company-wide assignments granted: %d new", granted)

	log.Println("the role admin is assigned")
	return nil
}
