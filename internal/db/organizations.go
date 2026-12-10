package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Organizations: a company on this server, owning hosted domains
// (migration 079, docs/corporate-plan.md stage 1.1).

var (
	// ErrOrgNotFound: no organization with that id.
	ErrOrgNotFound = errors.New("organization not found")
	// ErrOrgNameTaken: another organization has this name (case ignored).
	ErrOrgNameTaken = errors.New("organization name is taken")
	// ErrOrgHasDomains: an organization is deleted only once it has no domains.
	ErrOrgHasDomains = errors.New("organization has domains")
)

// nullOrgID stores 0 as NULL — "no organization".
func nullOrgID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// CreateOrganization adds an organization. ErrOrgNameTaken if the name is in
// use.
func (db *DB) CreateOrganization(name string) (*models.Organization, error) {
	o := &models.Organization{Name: strings.TrimSpace(name), CreatedAt: timeutil.Now()}
	err := db.QueryRow(`INSERT INTO organizations (name, created_at) VALUES ($1, $2) RETURNING id`,
		o.Name, o.CreatedAt).Scan(&o.ID)
	if isUniqueViolation(err) {
		return nil, ErrOrgNameTaken
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create organization: %w", err)
	}
	return o, nil
}

// GetOrganization returns one organization; ErrOrgNotFound if there is none.
func (db *DB) GetOrganization(id int64) (*models.Organization, error) {
	o := &models.Organization{}
	err := db.QueryRow(`SELECT id, name, created_at FROM organizations WHERE id = $1`, id).
		Scan(&o.ID, &o.Name, &o.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrOrgNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get organization: %w", err)
	}
	return o, nil
}

// ListOrganizations returns every organization, by name.
func (db *DB) ListOrganizations() ([]*models.Organization, error) {
	rows, err := db.Query(`SELECT id, name, created_at FROM organizations ORDER BY lower(name), id`)
	if err != nil {
		return nil, fmt.Errorf("failed to list organizations: %w", err)
	}
	defer rows.Close()
	var out []*models.Organization
	for rows.Next() {
		o := &models.Organization{}
		if err := rows.Scan(&o.ID, &o.Name, &o.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan organization: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// RenameOrganization changes the name.
func (db *DB) RenameOrganization(id int64, name string) error {
	res, err := db.Exec(`UPDATE organizations SET name = $1 WHERE id = $2`, strings.TrimSpace(name), id)
	if isUniqueViolation(err) {
		return ErrOrgNameTaken
	}
	if err != nil {
		return fmt.Errorf("failed to rename organization: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrOrgNotFound
	}
	return nil
}

// DeleteOrganization removes an organization without domains, together with
// its administrators; returns their ids so their sessions can be closed.
// ErrOrgHasDomains while any domain still belongs to it.
func (db *DB) DeleteOrganization(id int64) ([]int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed to delete organization: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	var exists, hasDomains bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE),
		EXISTS (SELECT 1 FROM domains WHERE organization_id = $1)`, id).Scan(&exists, &hasDomains); err != nil {
		return nil, fmt.Errorf("failed to delete organization: %w", err)
	}
	if !exists {
		return nil, ErrOrgNotFound
	}
	if hasDomains {
		return nil, ErrOrgHasDomains
	}
	admins, err := queryIDs(tx, `SELECT id FROM users WHERE admin_org_id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("failed to delete organization: %w", err)
	}
	// Administrators go explicitly, not only by the cascade: DeleteUser-style
	// cleanup is not needed for them (no mail), but the order must not depend
	// on the constraint.
	if _, err := tx.Exec(`DELETE FROM users WHERE admin_org_id = $1`, id); err != nil {
		return nil, fmt.Errorf("failed to delete organization admins: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM organizations WHERE id = $1`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrOrgNotFound
		}
		return nil, fmt.Errorf("failed to delete organization: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to delete organization: %w", err)
	}
	return admins, nil
}

func queryIDs(tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetDomainOrganization moves a domain into an organization (orgID) or out of
// any (0). A domain is registered under an account (domains.user_id, and its
// administrator-made mailboxes under the same one): when that account is an
// administrator of another organization, the domain would leave with them, so
// it passes to actingAdminID. ErrDomainNotFound / ErrOrgNotFound when either
// is missing.
func (db *DB) SetDomainOrganization(domainID, orgID, actingAdminID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("failed to set domain organization: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	if orgID != 0 {
		var ok bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1 FOR SHARE)`, orgID).Scan(&ok); err != nil {
			return fmt.Errorf("failed to set domain organization: %w", err)
		}
		if !ok {
			return ErrOrgNotFound
		}
	}
	var owner, ownerOrg int64
	err = tx.QueryRow(`SELECT d.user_id, COALESCE(u.admin_org_id, 0) FROM domains d JOIN users u ON u.id = d.user_id
		WHERE d.id = $1 FOR UPDATE OF d`, domainID).Scan(&owner, &ownerOrg)
	if err == sql.ErrNoRows {
		return ErrDomainNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to set domain organization: %w", err)
	}
	if _, err := tx.Exec(`UPDATE domains SET organization_id = $1 WHERE id = $2`, nullOrgID(orgID), domainID); err != nil {
		return fmt.Errorf("failed to set domain organization: %w", err)
	}
	if ownerOrg != 0 && ownerOrg != orgID {
		if err := passDomain(tx, domainID, owner, actingAdminID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to set domain organization: %w", err)
	}
	return nil
}

// passDomain re-registers a domain, and the mailboxes registered with it,
// from one account to another.
func passDomain(tx *sql.Tx, domainID, from, to int64) error {
	if _, err := tx.Exec(`UPDATE domains SET user_id = $1 WHERE id = $2 AND user_id = $3`, to, domainID, from); err != nil {
		return fmt.Errorf("failed to pass domain: %w", err)
	}
	if _, err := tx.Exec(`UPDATE mailboxes SET user_id = $1 WHERE domain_id = $2 AND user_id = $3`, to, domainID, from); err != nil {
		return fmt.Errorf("failed to pass mailboxes: %w", err)
	}
	return nil
}

// DeleteOrgAdmin removes an administrator of organization orgID. The
// organization's domains and mailboxes registered under them pass to heirID
// first — otherwise the cascade on users would delete them.
func (db *DB) DeleteOrgAdmin(id, orgID, heirID int64) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("failed to delete organization admin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	domains, err := queryIDs(tx, `SELECT id FROM domains WHERE user_id = $1 FOR UPDATE`, id)
	if err != nil {
		return fmt.Errorf("failed to delete organization admin: %w", err)
	}
	for _, d := range domains {
		if err := passDomain(tx, d, id, heirID); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`DELETE FROM users WHERE id = $1 AND is_admin AND admin_org_id = $2`, id, orgID)
	if err != nil {
		return fmt.Errorf("failed to delete organization admin: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrOrgNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to delete organization admin: %w", err)
	}
	return nil
}

// GetDomainsByOrganization returns the organization's domains, verified or
// still waiting for the DNS check.
func (db *DB) GetDomainsByOrganization(orgID int64) ([]*models.Domain, error) {
	return db.queryDomains(`SELECT `+domainColumns+` FROM domains WHERE organization_id = $1 ORDER BY domain`, orgID)
}

// VerifyOrgDomain marks an organization's domain verified by method — like
// VerifyDomain, but any administrator of the organization may finish what
// another one started. ErrDomainNotFound if the domain is not the
// organization's; ErrDomainTaken if somebody verified the name first.
func (db *DB) VerifyOrgDomain(id, orgID int64, method string) error {
	var owner int64
	err := db.QueryRow(`SELECT user_id FROM domains WHERE id = $1 AND organization_id = $2`, id, orgID).Scan(&owner)
	if err == sql.ErrNoRows {
		return ErrDomainNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to verify domain: %w", err)
	}
	return db.VerifyDomain(id, owner, method)
}

// CreateOrgAdmin creates an administrator limited to one organization.
func (db *DB) CreateOrgAdmin(username, passwordHash string, orgID int64) (*models.User, error) {
	now := timeutil.Now()
	u := &models.User{Username: username, PasswordHash: passwordHash, IsAdminFlag: true, AdminOrgID: orgID, CreatedAt: now, UpdatedAt: now}
	err := db.QueryRow(`
		INSERT INTO users (username, password_hash, recovery_key_hash, is_admin, admin_org_id, created_at, updated_at)
		VALUES ($1, $2, '', true, $3, $4, $4)
		RETURNING id`, username, passwordHash, orgID, now).Scan(&u.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to create organization admin: %w", err)
	}
	return u, nil
}

// CountServerAdmins: active administrators of the whole server. The last one
// is never deleted — organization administrators cannot manage the server.
func (db *DB) CountServerAdmins() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE COALESCE(is_admin, false) AND admin_org_id IS NULL
		AND NOT COALESCE(is_banned, false)`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("failed to count server admins: %w", err)
	}
	return n, nil
}
