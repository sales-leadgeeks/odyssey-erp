-- name: CreateUser :one
-- The administrator knows this password, so its owner chooses another one.
INSERT INTO users (email, name, password_hash, is_active, password_change_required, created_at, updated_at)
SELECT sqlc.arg(email), sqlc.arg(name), sqlc.arg(password_hash), TRUE, TRUE, NOW(), NOW()
WHERE NOT EXISTS (SELECT 1 FROM users u WHERE LOWER(u.email) = LOWER(sqlc.arg(email)))
ON CONFLICT (email) DO NOTHING
RETURNING id;
