package db

import (
	"database/sql"
	"fmt"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// CreateUser creates a new user with recovery key. The first user ever created
// on the installation is automatically promoted to admin so a fresh deployment
// has someone who can configure OAuth and manage other users.
func (db *DB) CreateUser(username, passwordHash, email, recoveryKeyHash string) (*models.User, error) {
	return db.CreateUserApproval(username, passwordHash, email, recoveryKeyHash, true)
}

// CreateUserApproval is CreateUser with the approval state: approved=false —
// a sign-up under moderated registration, waiting for an administrator.
func (db *DB) CreateUserApproval(username, passwordHash, email, recoveryKeyHash string, approved bool) (*models.User, error) {
	user := &models.User{
		Username:        username,
		PasswordHash:    passwordHash,
		Email:           email,
		RecoveryKeyHash: recoveryKeyHash,
		CreatedAt:       timeutil.Now(),
		UpdatedAt:       timeutil.Now(),
	}

	var emailVal sql.NullString
	if email != "" {
		emailVal = sql.NullString{String: email, Valid: true}
	}

	// First-user-as-admin: derive is_admin from a SELECT inside the same statement
	// so two concurrent first-time registrations can't both end up admin.
	query := `
		INSERT INTO users (username, password_hash, email, recovery_key_hash, is_admin, approved, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NOT EXISTS (SELECT 1 FROM users), $7, $5, $6)
		RETURNING id, is_admin
	`

	err := db.QueryRow(query, user.Username, user.PasswordHash, emailVal, user.RecoveryKeyHash, user.CreatedAt, user.UpdatedAt, approved).Scan(&user.ID, &user.IsAdminFlag)
	user.PendingFlag = !approved && !user.IsAdminFlag
	if err != nil {
		return nil, fmt.Errorf("failed to create user: %w", err)
	}

	return user, nil
}

// GetUserByUsername retrieves a user by username
func (db *DB) GetUserByUsername(username string) (*models.User, error) {
	user := &models.User{}
	query := `
		SELECT id, username, password_hash, email, language, recovery_key_hash, COALESCE(is_admin, false), COALESCE(is_banned, false), NOT COALESCE(approved, true), COALESCE(kind, 'user'), COALESCE(admin_org_id, 0), COALESCE(dir_org_id, 0), COALESCE(dir_blocked, false), created_at, updated_at
		FROM users
		WHERE username = $1
	`

	var email, language sql.NullString
	err := db.QueryRow(query, username).Scan(
		&user.ID, &user.Username, &user.PasswordHash, &email, &language, &user.RecoveryKeyHash, &user.IsAdminFlag, &user.IsBannedFlag, &user.PendingFlag, &user.Kind, &user.AdminOrgID, &user.DirOrgID, &user.DirBlocked, &user.CreatedAt, &user.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("user not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	if email.Valid {
		user.Email = email.String
	}
	if language.Valid {
		user.Language = language.String
	}

	return user, nil
}

// GetUsernameByID returns just the login name of a user — what notification
// routing needs, without the rest of the row.
func (db *DB) GetUsernameByID(id int64) (string, error) {
	var name string
	err := db.QueryRow(`SELECT username FROM users WHERE id = $1`, id).Scan(&name)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("user %d not found", id)
	}
	if err != nil {
		return "", fmt.Errorf("get username of user %d: %w", id, err)
	}
	return name, nil
}

// GetUserByID retrieves a user by ID
func (db *DB) GetUserByID(id int64) (*models.User, error) {
	user := &models.User{}
	query := `
		SELECT id, username, password_hash, email, language, recovery_key_hash, COALESCE(is_admin, false), COALESCE(is_banned, false), NOT COALESCE(approved, true), COALESCE(kind, 'user'), COALESCE(admin_org_id, 0), COALESCE(dir_org_id, 0), COALESCE(dir_blocked, false), created_at, updated_at
		FROM users
		WHERE id = $1
	`

	var email, language sql.NullString
	err := db.QueryRow(query, id).Scan(
		&user.ID, &user.Username, &user.PasswordHash, &email, &language, &user.RecoveryKeyHash, &user.IsAdminFlag, &user.IsBannedFlag, &user.PendingFlag, &user.Kind, &user.AdminOrgID, &user.DirOrgID, &user.DirBlocked, &user.CreatedAt, &user.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("user not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	if email.Valid {
		user.Email = email.String
	}
	if language.Valid {
		user.Language = language.String
	}

	return user, nil
}

// UpdateUser updates user information
func (db *DB) UpdateUser(user *models.User) error {
	user.UpdatedAt = timeutil.Now()
	query := `
		UPDATE users
		SET username = $1, password_hash = $2, email = $3, recovery_key_hash = $4, updated_at = $5
		WHERE id = $6
	`

	var emailVal sql.NullString
	if user.Email != "" {
		emailVal = sql.NullString{String: user.Email, Valid: true}
	}

	_, err := db.Exec(query, user.Username, user.PasswordHash, emailVal, user.RecoveryKeyHash, user.UpdatedAt, user.ID)
	if err != nil {
		return fmt.Errorf("failed to update user: %w", err)
	}

	return nil
}

// UpdatePasswordByRecoveryKey updates password using recovery key
func (db *DB) UpdatePasswordByRecoveryKey(username, newPasswordHash string) error {
	query := `
		UPDATE users
		SET password_hash = $1, updated_at = $2
		WHERE username = $3
	`

	_, err := db.Exec(query, newPasswordHash, timeutil.Now(), username)
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}

	return nil
}

// UpdatePassword updates user's password
func (db *DB) UpdatePassword(userID int64, newPasswordHash string) error {
	query := `
		UPDATE users
		SET password_hash = $1, updated_at = $2
		WHERE id = $3
	`

	_, err := db.Exec(query, newPasswordHash, timeutil.Now(), userID)
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}

	return nil
}

// UpdateLanguage updates user's language preference
func (db *DB) UpdateLanguage(userID int64, language string) error {
	query := `
		UPDATE users
		SET language = $1, updated_at = $2
		WHERE id = $3
	`

	_, err := db.Exec(query, language, timeutil.Now(), userID)
	if err != nil {
		return fmt.Errorf("failed to update language: %w", err)
	}

	return nil
}

// DeleteUser deletes a user and all associated data
func (db *DB) DeleteUser(id int64) error {
	// Delete user (CASCADE should handle related data)
	query := `DELETE FROM users WHERE id = $1`
	_, err := db.Exec(query, id)
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	return nil
}

// ListUsers returns all users ordered by id. Admin-only consumer.
func (db *DB) ListUsers() ([]*models.User, error) {
	query := `
		SELECT id, username, email, language, COALESCE(is_admin, false), COALESCE(is_banned, false), NOT COALESCE(approved, true), COALESCE(kind, 'user'), COALESCE(admin_org_id, 0), COALESCE(dir_org_id, 0), COALESCE(dir_blocked, false), created_at, updated_at
		FROM users
		ORDER BY id ASC
	`
	rows, err := db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to list users: %w", err)
	}
	defer rows.Close()

	var users []*models.User
	for rows.Next() {
		u := &models.User{}
		var email, language sql.NullString
		if err := rows.Scan(&u.ID, &u.Username, &email, &language, &u.IsAdminFlag, &u.IsBannedFlag, &u.PendingFlag, &u.Kind, &u.AdminOrgID, &u.DirOrgID, &u.DirBlocked, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan user: %w", err)
		}
		if email.Valid {
			u.Email = email.String
		}
		if language.Valid {
			u.Language = language.String
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration: %w", err)
	}
	return users, nil
}

// SetUserBanned flips the banned flag on a user. A banned user can't log in
// but their data is preserved (use DeleteUser to wipe).
func (db *DB) SetUserBanned(id int64, isBanned bool) error {
	_, err := db.Exec(`UPDATE users SET is_banned = $1, updated_at = $2 WHERE id = $3`, isBanned, timeutil.Now(), id)
	if err != nil {
		return fmt.Errorf("failed to update is_banned: %w", err)
	}
	return nil
}

// CountAdmins returns how many active admins exist. Used to refuse demoting/
// deleting the last admin so the installation never ends up unmanageable.
func (db *DB) CountAdmins() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE COALESCE(is_admin, false) = true AND COALESCE(is_banned, false) = false`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("failed to count admins: %w", err)
	}
	return n, nil
}

// ApproveUser lets a sign-up awaiting moderation in.
func (db *DB) ApproveUser(id int64) error {
	_, err := db.Exec(`UPDATE users SET approved = true, updated_at = $1 WHERE id = $2`, timeutil.Now(), id)
	if err != nil {
		return fmt.Errorf("failed to approve user: %w", err)
	}
	return nil
}
