package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Staff directory (migration 081, docs/corporate-plan.md stage 2): the card
// and type of every mailbox on an organization's domains.

// Mailbox types.
const (
	MailboxPerson    = "person"
	MailboxShared    = "shared"
	MailboxRoom      = "room"
	MailboxEquipment = "equipment"
)

// Where a card's photo came from.
const (
	PhotoFromDirectory = "directory"
	PhotoFromAdmin     = "admin"
	PhotoFromPerson    = "person"
)

// ErrCardNotFound: no such mailbox in the organization.
var ErrCardNotFound = errors.New("staff card not found")

// CardFields is the text of a card.
type CardFields struct {
	FullName    string
	JobTitle    string
	Department  string
	Phone       string
	Mobile      string
	ManagerID   int64 // the manager's mailbox; 0 — none
	Capacity    int
	Floor       string
	Description string
}

// StaffCard is one line of the staff directory.
type StaffCard struct {
	CardFields
	MailboxID      int64
	OrgID          int64
	UserID         int64 // whose own mailbox this is; 0 — the mailbox has its own account
	Address        string
	Type           string
	Enabled        bool
	Blocked        bool // the person may not sign in (directory or administrator)
	Managed        bool // the directory fills the card: read-only here
	ManagerName    string
	ManagerAddress string
	PhotoHash      string // "" — no photo
	PhotoSource    string
}

// DisplayName: the name, or the address while there is none.
func (c *StaffCard) DisplayName() string {
	if c.FullName != "" {
		return c.FullName
	}
	return c.Address
}

// The mailbox the directory synchronizes is the same one ListStaff picks:
// the person's first on the organization's domains.
const staffCardQuery = `
	SELECT m.id, d.organization_id, CASE WHEN m.principal_id IS NULL THEN m.user_id ELSE 0 END,
		m.local_part || '@' || d.domain, m.type, m.enabled AND d.enabled,
		m.principal_id IS NULL AND (u.dir_blocked OR COALESCE(u.is_banned, false)),
		m.principal_id IS NULL AND COALESCE(u.dir_org_id = d.organization_id, false)
			AND EXISTS (SELECT 1 FROM org_directories od WHERE od.organization_id = d.organization_id)
			AND NOT EXISTS (SELECT 1 FROM mailboxes m2 JOIN domains d2 ON d2.id = m2.domain_id
				WHERE m2.user_id = m.user_id AND m2.principal_id IS NULL
				  AND d2.organization_id = d.organization_id AND m2.id < m.id),
		COALESCE(c.full_name, ''), COALESCE(c.job_title, ''), COALESCE(c.department, ''),
		COALESCE(c.phone, ''), COALESCE(c.mobile, ''),
		COALESCE(mm.id, 0), COALESCE(mc.full_name, ''), COALESCE(mm.local_part || '@' || md.domain, ''),
		COALESCE(c.capacity, 0), COALESCE(c.floor, ''), COALESCE(c.description, ''),
		COALESCE(c.photo_hash, ''), COALESCE(c.photo_source, '')
	FROM mailboxes m
	JOIN domains d ON d.id = m.domain_id AND d.organization_id IS NOT NULL
	JOIN users u ON u.id = m.user_id
	LEFT JOIN mailbox_cards c ON c.mailbox_id = m.id
	LEFT JOIN (mailboxes mm JOIN domains md ON md.id = mm.domain_id)
		ON mm.id = c.manager_id AND md.organization_id = d.organization_id
	LEFT JOIN mailbox_cards mc ON mc.mailbox_id = mm.id`

func (db *DB) queryStaffCards(where string, args ...any) ([]StaffCard, error) {
	rows, err := db.Query(staffCardQuery+" "+where+` ORDER BY lower(COALESCE(NULLIF(c.full_name, ''), m.local_part)), m.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("staff cards: %w", err)
	}
	defer rows.Close()
	var out []StaffCard
	for rows.Next() {
		var c StaffCard
		if err := rows.Scan(&c.MailboxID, &c.OrgID, &c.UserID, &c.Address, &c.Type, &c.Enabled, &c.Blocked, &c.Managed,
			&c.FullName, &c.JobTitle, &c.Department, &c.Phone, &c.Mobile,
			&c.ManagerID, &c.ManagerName, &c.ManagerAddress,
			&c.Capacity, &c.Floor, &c.Description, &c.PhotoHash, &c.PhotoSource); err != nil {
			return nil, fmt.Errorf("scan staff card: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListStaffCards returns every mailbox of the organization with its card,
// blocked people included: the administrator's view.
func (db *DB) ListStaffCards(orgID int64) ([]StaffCard, error) {
	return db.queryStaffCards(`WHERE d.organization_id = $1`, orgID)
}

// GetStaffCard returns one card of the organization.
func (db *DB) GetStaffCard(orgID, mailboxID int64) (*StaffCard, error) {
	return oneCard(db.queryStaffCards(`WHERE d.organization_id = $1 AND m.id = $2`, orgID, mailboxID))
}

// OwnStaffCards returns the cards of the user's own mailboxes in
// organizations.
func (db *DB) OwnStaffCards(userID int64) ([]StaffCard, error) {
	return db.queryStaffCards(`WHERE d.verified AND m.user_id = $1 AND m.principal_id IS NULL`, userID)
}

func oneCard(list []StaffCard, err error) (*StaffCard, error) {
	if err != nil {
		return nil, err
	}
	if len(list) != 1 {
		return nil, ErrCardNotFound
	}
	return &list[0], nil
}

// SaveStaffCard stores the text of a card; the photo stays.
func (db *DB) SaveStaffCard(mailboxID int64, f CardFields) error {
	_, err := db.Exec(`
		INSERT INTO mailbox_cards (mailbox_id, full_name, job_title, department, phone, mobile, manager_id,
			capacity, floor, description, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (mailbox_id) DO UPDATE SET
			full_name = EXCLUDED.full_name, job_title = EXCLUDED.job_title, department = EXCLUDED.department,
			phone = EXCLUDED.phone, mobile = EXCLUDED.mobile, manager_id = EXCLUDED.manager_id,
			capacity = EXCLUDED.capacity, floor = EXCLUDED.floor, description = EXCLUDED.description,
			updated_at = EXCLUDED.updated_at`,
		mailboxID, f.FullName, f.JobTitle, f.Department, f.Phone, f.Mobile, nullOrgID(f.ManagerID),
		f.Capacity, f.Floor, f.Description, timeutil.Now())
	if err != nil {
		return fmt.Errorf("save staff card: %w", err)
	}
	return nil
}

// PhotoHash is how a stored photo is compared with a new one.
func PhotoHash(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SetStaffPhoto stores the card's photo; empty data removes it.
func (db *DB) SetStaffPhoto(mailboxID int64, data []byte, mime, source string) error {
	var arg any = data
	if len(data) == 0 {
		arg, mime, source = nil, "", ""
	}
	_, err := db.Exec(`
		INSERT INTO mailbox_cards (mailbox_id, photo, photo_mime, photo_hash, photo_source, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (mailbox_id) DO UPDATE SET photo = EXCLUDED.photo, photo_mime = EXCLUDED.photo_mime,
			photo_hash = EXCLUDED.photo_hash, photo_source = EXCLUDED.photo_source, updated_at = EXCLUDED.updated_at`,
		mailboxID, arg, mime, PhotoHash(data), source, timeutil.Now())
	if err != nil {
		return fmt.Errorf("set staff photo: %w", err)
	}
	return nil
}

// GetStaffPhoto returns a card's photo; nil — none. The caller has checked
// who is asking.
func (db *DB) GetStaffPhoto(mailboxID int64) (data []byte, mime string, err error) {
	err = db.QueryRow(`SELECT photo, photo_mime FROM mailbox_cards WHERE mailbox_id = $1`, mailboxID).Scan(&data, &mime)
	if err != nil && err != sql.ErrNoRows {
		return nil, "", fmt.Errorf("staff photo: %w", err)
	}
	return data, mime, nil
}

// ColleaguePhoto returns the staff photo behind an address if the viewer
// belongs to the same organization; nil otherwise. Blocked people are not
// in the colleagues' directory, so neither is their photo.
func (db *DB) ColleaguePhoto(viewerID int64, email string) (data []byte, mime string, err error) {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return nil, "", nil
	}
	err = db.QueryRow(`
		SELECT c.photo, c.photo_mime
		FROM mailboxes m
		JOIN domains d ON d.id = m.domain_id AND d.verified AND d.organization_id IS NOT NULL
		JOIN users u ON u.id = m.user_id
		JOIN mailbox_cards c ON c.mailbox_id = m.id AND c.photo IS NOT NULL
		WHERE d.domain = $2 AND lower(m.local_part) = $3
		  AND NOT (m.principal_id IS NULL AND (u.dir_blocked OR COALESCE(u.is_banned, false)))
		  AND EXISTS (SELECT 1 FROM mailboxes vm JOIN domains vd ON vd.id = vm.domain_id
			WHERE vd.organization_id = d.organization_id AND vd.verified
			  AND COALESCE(vm.principal_id, vm.user_id) = $1)`,
		viewerID, domain, local).Scan(&data, &mime)
	if err != nil && err != sql.ErrNoRows {
		return nil, "", fmt.Errorf("colleague photo: %w", err)
	}
	return data, mime, nil
}

// StaffSenderName is the name from the card of the user's own mailbox, for
// a From without one; "" — no card or no name.
func (db *DB) StaffSenderName(userID int64, email string) (string, error) {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return "", nil
	}
	var name string
	err := db.QueryRow(`
		SELECT c.full_name FROM mailboxes m
		JOIN domains d ON d.id = m.domain_id AND d.verified AND d.organization_id IS NOT NULL
		JOIN mailbox_cards c ON c.mailbox_id = m.id
		WHERE d.domain = $2 AND lower(m.local_part) = $3 AND COALESCE(m.principal_id, m.user_id) = $1`,
		userID, domain, local).Scan(&name)
	if err != nil && err != sql.ErrNoRows {
		return "", fmt.Errorf("staff sender name: %w", err)
	}
	return name, nil
}

// SetMailboxType says what a mailbox is.
func (db *DB) SetMailboxType(mailboxID int64, typ string) error {
	if _, err := db.Exec(`UPDATE mailboxes SET type = $1 WHERE id = $2`, typ, mailboxID); err != nil {
		return fmt.Errorf("set mailbox type: %w", err)
	}
	return nil
}

// OrgShowsMobile: colleagues see each other's mobile numbers.
func (db *DB) OrgShowsMobile(orgID int64) (bool, error) {
	var v bool
	if err := db.QueryRow(`SELECT show_mobile FROM organizations WHERE id = $1`, orgID).Scan(&v); err != nil {
		return false, fmt.Errorf("organization mobile setting: %w", err)
	}
	return v, nil
}

// SetOrgShowsMobile changes it.
func (db *DB) SetOrgShowsMobile(orgID int64, v bool) error {
	if _, err := db.Exec(`UPDATE organizations SET show_mobile = $1 WHERE id = $2`, v, orgID); err != nil {
		return fmt.Errorf("organization mobile setting: %w", err)
	}
	return nil
}
