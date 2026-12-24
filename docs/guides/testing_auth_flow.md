# Testing Authentication & Security Flows Locally

This guide provides step-by-step instructions for testing the end-to-end authentication flows in Odyssey ERP, including standard login and 2-Factor Authentication (MFA/TOTP). How it works is described in [Sign-in and sessions](sign-in.md).

## Prerequisites

Ensure your local development environment is running:

1. **Start dependencies** (PostgreSQL, Redis, Mailpit, Gotenberg):
   ```bash
   docker compose up -d postgres redis mailpit gotenberg
   ```
2. **Apply migrations and seed the database**:
   ```bash
   PG_DSN=postgres://odyssey:odyssey@127.0.0.1:5432/odyssey?sslmode=disable make migrate-up
   PG_DSN=postgres://odyssey:odyssey@127.0.0.1:5432/odyssey?sslmode=disable make seed
   ```
3. **Run the Go application**:
   ```bash
   make air
   # OR
   go run cmd/odyssey/main.go
   ```

## 1. Testing Standard Login

1. Open your browser and navigate to `http://localhost:8080/auth/login`.
2. Enter the default administrator credentials:
   - **Email:** `admin@odyssey.test`
   - **Password:** `admin`
3. Click **Masuk**. You should be redirected to the main dashboard `/`.

## 2. Testing 2FA / MFA Setup (TOTP)

1. While logged in as `admin@odyssey.test`, click on your user profile picture in the top-right corner to open the dropdown menu.
2. Select **Setup MFA**.
3. You will be presented with a **Setup Key** (a secret code).
4. Use a TOTP authenticator application to generate a 6-digit code.
   - **Option A:** Use an app like Google Authenticator, Authy, or 1Password.
   - **Option B:** Use the command line `oathtool`:
     ```bash
     oathtool -b --totp "YOUR_SETUP_KEY"
     ```
5. Enter the code and your password, and click **Aktifkan**.
6. Ten recovery codes appear, once. Other sessions of the account have ended.

## 3. Testing 2FA / MFA Login Verification

1. After enabling MFA, open the user dropdown and click **Keluar** to log out.
2. Navigate back to `http://localhost:8080/auth/login`.
3. Log in again with `admin@odyssey.test` and `admin`.
4. The system will detect that MFA is enabled and intercept the login, redirecting you to `/auth/mfa/verify`.
5. Enter the current 6-digit TOTP code from your authenticator app (or `oathtool`).
6. Upon successful verification, you will be securely logged into the dashboard.

## Troubleshooting

- **Database Connection Issues:** Ensure `PG_DSN` is correctly exported in your terminal session if you are running outside of Docker.
- **Invalid OTP Code:** TOTP is time-sensitive. Ensure your system clock is accurate.
