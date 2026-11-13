-- name: ListUsers :many
SELECT id, email, name, is_active, created_at, updated_at 
FROM users 
ORDER BY id;

-- name: CreateUser :one
INSERT INTO users (email, name, password_hash, is_active, created_at, updated_at)
VALUES ($1, $2, $3, TRUE, NOW(), NOW())
ON CONFLICT (email) DO NOTHING
RETURNING id;
