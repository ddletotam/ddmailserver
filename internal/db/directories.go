package db

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/crypto"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Directories of organizations and their staff (migration 080,
// docs/corporate-plan.md stages 1.2–1.4).

// ErrNoDirectory: the organization has no directory configured.
var ErrNoDirectory = errors.New("organization has no directory")

// OrgDirectory is the stored connection; BindPassword is decrypted.
type OrgDirectory struct {
	OrgID                int64
	Kind                 string
	URLs                 string // space-separated
	StartTLS             bool
	CAPEM                string
	BindDN               string
	BindPassword         string
	BaseDN               string
	UserFilter           string
	LockoutThreshold     int
	LockoutWindowMinutes int
	SyncIntervalMinutes  int
	Enabled              bool
	LastSyncAt           int64
	LastSyncOK           bool
	LastSyncError        string
	UpdatedAt            int64
}

const orgDirectoryColumns = `organization_id, kind, urls, start_tls, ca_pem, bind_dn, bind_password, base_dn,
	user_filter, lockout_threshold, lockout_window_minutes, sync_interval_minutes, enabled,
	COALESCE(last_sync_at, 0), COALESCE(last_sync_ok, false), last_sync_error, updated_at`

func (db *DB) scanOrgDirectory(row interface{ Scan(...any) error }) (*OrgDirectory, error) {
	d := &OrgDirectory{}
	var enc string
	err := row.Scan(&d.OrgID, &d.Kind, &d.URLs, &d.StartTLS, &d.CAPEM, &d.BindDN, &enc, &d.BaseDN,
		&d.UserFilter, &d.LockoutThreshold, &d.LockoutWindowMinutes, &d.SyncIntervalMinutes, &d.Enabled,
		&d.LastSyncAt, &d.LastSyncOK, &d.LastSyncError, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if enc != "" {
		if d.BindPassword, err = db.decryptSecret(enc); err != nil {
			return nil, fmt.Errorf("decrypt directory password: %w", err)
		}
	}
	return d, nil
}

// GetOrgDirectory returns the organization's directory; ErrNoDirectory if
// none is configured.
func (db *DB) GetOrgDirectory(orgID int64) (*OrgDirectory, error) {
	d, err := db.scanOrgDirectory(db.QueryRow(`SELECT `+orgDirectoryColumns+` FROM org_directories WHERE organization_id = $1`, orgID))
	if err == sql.ErrNoRows {
		return nil, ErrNoDirectory
	}
	if err != nil {
		return nil, fmt.Errorf("get directory: %w", err)
	}
	return d, nil
}

// ListEnabledDirectories: every directory that is switched on.
func (db *DB) ListEnabledDirectories() ([]*OrgDirectory, error) {
	rows, err := db.Query(`SELECT ` + orgDirectoryColumns + ` FROM org_directories WHERE enabled`)
	if err != nil {
		return nil, fmt.Errorf("list directories: %w", err)
	}
	defer rows.Close()
	var out []*OrgDirectory
	for rows.Next() {
		d, err := db.scanOrgDirectory(rows)
		if err != nil {
			return nil, fmt.Errorf("scan directory: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SaveOrgDirectory creates or replaces the organization's directory. An
// empty BindPassword keeps the stored one.
func (db *DB) SaveOrgDirectory(d *OrgDirectory) error {
	enc := ""
	if d.BindPassword != "" {
		var err error
		if enc, err = crypto.EncryptPassword(d.BindPassword, db.encryptionKey); err != nil {
			return fmt.Errorf("encrypt directory password: %w", err)
		}
	}
	now := timeutil.Now()
	_, err := db.Exec(`
		INSERT INTO org_directories (organization_id, kind, urls, start_tls, ca_pem, bind_dn, bind_password, base_dn,
			user_filter, lockout_threshold, lockout_window_minutes, sync_interval_minutes, enabled, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)
		ON CONFLICT (organization_id) DO UPDATE SET
			kind = EXCLUDED.kind, urls = EXCLUDED.urls, start_tls = EXCLUDED.start_tls, ca_pem = EXCLUDED.ca_pem,
			bind_dn = EXCLUDED.bind_dn,
			bind_password = CASE WHEN EXCLUDED.bind_password = '' THEN org_directories.bind_password ELSE EXCLUDED.bind_password END,
			base_dn = EXCLUDED.base_dn, user_filter = EXCLUDED.user_filter,
			lockout_threshold = EXCLUDED.lockout_threshold, lockout_window_minutes = EXCLUDED.lockout_window_minutes,
			sync_interval_minutes = EXCLUDED.sync_interval_minutes, enabled = EXCLUDED.enabled,
			updated_at = EXCLUDED.updated_at`,
		d.OrgID, d.Kind, d.URLs, d.StartTLS, d.CAPEM, d.BindDN, enc, d.BaseDN, d.UserFilter,
		d.LockoutThreshold, d.LockoutWindowMinutes, d.SyncIntervalMinutes, d.Enabled, now)
	if err != nil {
		return fmt.Errorf("save directory: %w", err)
	}
	d.UpdatedAt = now
	return nil
}

// DeleteOrgDirectory removes the directory. Staff stay; they can no longer
// sign in (no directory to check their password) until it is configured
// again.
func (db *DB) DeleteOrgDirectory(orgID int64) error {
	if _, err := db.Exec(`DELETE FROM org_directories WHERE organization_id = $1`, orgID); err != nil {
		return fmt.Errorf("delete directory: %w", err)
	}
	return nil
}

// DirectorySyncLog is one synchronization run.
type DirectorySyncLog struct {
	ID                                        int64
	OrgID                                     int64
	StartedAt, FinishedAt                     int64
	OK                                        bool
	Found, Added, Updated, Blocked, Unblocked int
	Error                                     string
	Details                                   string
}

// RecordDirectorySync stores a run and the directory's last status.
func (db *DB) RecordDirectorySync(l *DirectorySyncLog) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("record sync: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := tx.QueryRow(`
		INSERT INTO directory_sync_log (organization_id, started_at, finished_at, ok, found, added, updated, blocked, unblocked, error, details)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		l.OrgID, l.StartedAt, l.FinishedAt, l.OK, l.Found, l.Added, l.Updated, l.Blocked, l.Unblocked, l.Error, l.Details,
	).Scan(&l.ID); err != nil {
		return fmt.Errorf("record sync: %w", err)
	}
	if _, err := tx.Exec(`UPDATE org_directories SET last_sync_at = $1, last_sync_ok = $2, last_sync_error = $3
		WHERE organization_id = $4`, l.FinishedAt, l.OK, l.Error, l.OrgID); err != nil {
		return fmt.Errorf("record sync: %w", err)
	}
	// Keep the newest 200 runs of the organization.
	if _, err := tx.Exec(`DELETE FROM directory_sync_log WHERE organization_id = $1 AND id NOT IN
		(SELECT id FROM directory_sync_log WHERE organization_id = $1 ORDER BY started_at DESC, id DESC LIMIT 200)`, l.OrgID); err != nil {
		return fmt.Errorf("record sync: %w", err)
	}
	return tx.Commit()
}

// ListDirectorySyncLog returns the newest runs.
func (db *DB) ListDirectorySyncLog(orgID int64, limit int) ([]DirectorySyncLog, error) {
	rows, err := db.Query(`SELECT id, organization_id, started_at, finished_at, ok, found, added, updated, blocked, unblocked, error, details
		FROM directory_sync_log WHERE organization_id = $1 ORDER BY started_at DESC, id DESC LIMIT $2`, orgID, limit)
	if err != nil {
		return nil, fmt.Errorf("list sync log: %w", err)
	}
	defer rows.Close()
	var out []DirectorySyncLog
	for rows.Next() {
		var l DirectorySyncLog
		if err := rows.Scan(&l.ID, &l.OrgID, &l.StartedAt, &l.FinishedAt, &l.OK, &l.Found, &l.Added, &l.Updated,
			&l.Blocked, &l.Unblocked, &l.Error, &l.Details); err != nil {
			return nil, fmt.Errorf("scan sync log: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// StaffMember is a user tied to an organization's directory.
type StaffMember struct {
	UserID    int64
	Username  string
	GUID      string
	DN        string
	Login     string
	Blocked   bool // dir_blocked
	MailboxID int64
	Address   string // their mailbox on the organization's domain; "" — none
}

// ListStaff returns the organization's directory-tied users.
func (db *DB) ListStaff(orgID int64) ([]StaffMember, error) {
	rows, err := db.Query(`
		SELECT u.id, u.username, u.dir_guid, u.dir_dn, u.dir_login, u.dir_blocked,
			COALESCE(m.id, 0), COALESCE(m.local_part || '@' || d.domain, '')
		FROM users u
		LEFT JOIN LATERAL (
			SELECT mb.id, mb.local_part, mb.domain_id FROM mailboxes mb
			JOIN domains dd ON dd.id = mb.domain_id AND dd.organization_id = $1
			WHERE mb.user_id = u.id AND mb.principal_id IS NULL ORDER BY mb.id LIMIT 1
		) m ON true
		LEFT JOIN domains d ON d.id = m.domain_id
		WHERE u.dir_org_id = $1 ORDER BY u.id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list staff: %w", err)
	}
	defer rows.Close()
	var out []StaffMember
	for rows.Next() {
		var s StaffMember
		if err := rows.Scan(&s.UserID, &s.Username, &s.GUID, &s.DN, &s.Login, &s.Blocked, &s.MailboxID, &s.Address); err != nil {
			return nil, fmt.Errorf("scan staff: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetStaffGUID returns the directory GUID of a member of staff.
func (db *DB) GetStaffGUID(userID int64) (string, error) {
	var guid string
	if err := db.QueryRow(`SELECT dir_guid FROM users WHERE id = $1 AND dir_org_id IS NOT NULL`, userID).Scan(&guid); err != nil {
		return "", fmt.Errorf("staff guid: %w", err)
	}
	return guid, nil
}

var usernameUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// staffUsername derives the account name from the address:
// ivan.ivanov@romashka.ru → ivan.ivanov.romashka.ru (people sign in with the
// address; the name only has to be unique).
func staffUsername(address string) string {
	n := usernameUnsafe.ReplaceAllString(strings.ReplaceAll(strings.ToLower(address), "@", "."), "-")
	if len(n) > 200 {
		n = n[:200]
	}
	return n
}

// ErrAddressTaken: the address already belongs to another mailbox.
var ErrAddressTaken = errors.New("address already taken")

// CreateStaff creates a member of staff: a user tied to the directory entry
// and their mailbox (local@domain) on a domain of the organization. The
// password stays in the directory: the stored hash never matches.
func (db *DB) CreateStaff(orgID int64, guid, dn, login string, domainID int64, local string, blocked bool) (*models.User, error) {
	var domain string
	if err := db.QueryRow(`SELECT domain FROM domains WHERE id = $1 AND organization_id = $2 AND verified`, domainID, orgID).Scan(&domain); err != nil {
		return nil, fmt.Errorf("staff domain: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("create staff: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	var taken bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM mailboxes WHERE domain_id = $1 AND local_part = $2)`, domainID, local).Scan(&taken); err != nil {
		return nil, fmt.Errorf("create staff: %w", err)
	}
	if taken {
		return nil, ErrAddressTaken
	}
	base := staffUsername(local + "@" + domain)
	name := base
	for i := 2; ; i++ {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE username = $1)`, name).Scan(&exists); err != nil {
			return nil, fmt.Errorf("create staff: %w", err)
		}
		if !exists {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	now := timeutil.Now()
	u := &models.User{Username: name, PasswordHash: "!", Kind: "user", DirOrgID: orgID, DirBlocked: blocked, CreatedAt: now, UpdatedAt: now}
	if err := tx.QueryRow(`
		INSERT INTO users (username, password_hash, recovery_key_hash, language, kind, approved,
			dir_org_id, dir_guid, dir_dn, dir_login, dir_blocked, created_at, updated_at)
		VALUES ($1, '!', '', 'ru', 'user', true, $2, $3, $4, $5, $6, $7, $7) RETURNING id`,
		name, orgID, guid, dn, login, blocked, now).Scan(&u.ID); err != nil {
		return nil, fmt.Errorf("create staff user: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO mailboxes (user_id, domain_id, local_part, enabled, created_at) VALUES ($1, $2, $3, true, $4)`,
		u.ID, domainID, local, now); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrAddressTaken
		}
		return nil, fmt.Errorf("create staff mailbox: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create staff: %w", err)
	}
	if err := db.EnsureDefaultFolders(u.ID); err != nil {
		return nil, fmt.Errorf("staff folders: %w", err)
	}
	return u, nil
}

// UpdateStaff stores what the directory says now about a member of staff.
func (db *DB) UpdateStaff(userID int64, dn, login string, blocked bool) error {
	_, err := db.Exec(`UPDATE users SET dir_dn = $1, dir_login = $2, dir_blocked = $3, updated_at = $4 WHERE id = $5`,
		dn, login, blocked, timeutil.Now(), userID)
	if err != nil {
		return fmt.Errorf("update staff: %w", err)
	}
	return nil
}

// MoveStaffMailbox gives a member of staff's mailbox a new address on a
// domain of the same organization (the directory changed their mail).
// Mail stays where it is. ErrAddressTaken if the new address is in use.
func (db *DB) MoveStaffMailbox(mailboxID, domainID int64, local string) error {
	_, err := db.Exec(`UPDATE mailboxes SET domain_id = $1, local_part = $2 WHERE id = $3`, domainID, local, mailboxID)
	if isUniqueViolation(err) {
		return ErrAddressTaken
	}
	if err != nil {
		return fmt.Errorf("move staff mailbox: %w", err)
	}
	return nil
}
