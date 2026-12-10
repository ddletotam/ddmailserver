package db

import (
	"errors"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/models"
	"golang.org/x/crypto/bcrypt"
)

// ErrDirectoryUnavailable: the organization's directory could not answer —
// the password was not checked at all. Sign-in is refused (owner's
// decision 2026-12-10: no grace sign-in), but it is not a wrong password and
// must not count as one.
var ErrDirectoryUnavailable = errors.New("directory unavailable")

// DirectoryPasswordCheck checks a member of staff's password in their
// organization's directory: nil — right, ErrInvalidCredentials — wrong or
// the directory refuses the person, ErrDirectoryUnavailable — no answer.
type DirectoryPasswordCheck func(u *models.User, password string) error

// SetDirectoryPasswordCheck plugs in the directory (internal/directory).
func (db *DB) SetDirectoryPasswordCheck(f DirectoryPasswordCheck) { db.dirPassword = f }

// CheckUserPassword checks the sign-in password of an account: the
// directory's for a member of staff, the stored hash for everyone else.
// Application passwords are not accepted here (see AuthenticateProtocol).
func (db *DB) CheckUserPassword(u *models.User, password string) error {
	if u.FromDirectory() {
		if password == "" {
			return ErrInvalidCredentials
		}
		if db.dirPassword == nil {
			return ErrDirectoryUnavailable
		}
		return db.dirPassword(u, password)
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return ErrInvalidCredentials
	}
	return nil
}

// ErrInvalidCredentials is what every protocol endpoint reports outward. The
// reason a login failed — no such user, wrong password, revoked app password —
// stays in the log and never reaches the client, so a caller cannot probe which
// usernames exist.
var ErrInvalidCredentials = errors.New("invalid credentials")

// AuthenticateProtocol resolves a login on a protocol endpoint: IMAP, SMTP,
// CalDAV or CardDAV. It accepts either the account password or one of the
// user's application passwords.
//
// The web and desktop logins deliberately do NOT call this. An application
// password that reached the UI could mint more of itself and read the rest,
// which would defeat the point of issuing a scoped credential at all — see
// migrations/047. Those paths keep verifying PasswordHash directly.
//
// `username` may arrive in either form: some clients insist on an email-shaped
// login. The domain part is dropped, matching what IMAP and SMTP already did
// before this helper existed.
func (db *DB) AuthenticateProtocol(username, secret string) (*models.User, error) {
	// A hosted mailbox with its own account signs in with its full address
	// (migration 063, docs/mailbox-accounts-plan.md). Any other address-shaped
	// login keeps the old meaning: the user whose name is the local part.
	if strings.Contains(username, "@") {
		if mb, err := db.GetUserByUsername(strings.ToLower(strings.TrimSpace(username))); err == nil && mb.IsMailbox() {
			if bcrypt.CompareHashAndPassword([]byte(mb.PasswordHash), []byte(secret)) != nil || mb.Blocked() {
				return nil, ErrInvalidCredentials
			}
			active, err := db.mailboxPrincipalActive(mb.ID)
			if err != nil {
				return nil, err
			}
			if !active {
				return nil, ErrInvalidCredentials
			}
			db.TouchActive(mb.ID)
			return mb, nil
		}
	}
	var user *models.User
	var err error
	if strings.Contains(username, "@") {
		// An address of an organization's domain names a member of staff:
		// their mailbox, or their directory login (UPN). It never falls back
		// to a server user of the same local part — the organization is
		// decided by the domain (docs/corporate-plan.md, 1.3).
		user, err = db.userByOrgLogin(username)
		if err == errNotOrgDomain {
			user, err = nil, nil
		} else if err != nil {
			return nil, ErrInvalidCredentials
		}
	}
	if user == nil {
		// The address of a mailbox «для себя» signs into its owner's account.
		if strings.Contains(username, "@") {
			if owner, err := db.UserByMailboxAddress(username); err == nil {
				username = owner.Username
			}
		}
		if idx := strings.IndexByte(username, '@'); idx != -1 {
			username = username[:idx]
		}
		user, err = db.GetUserByUsername(username)
		if err != nil {
			return nil, ErrInvalidCredentials
		}
	}
	// Administrator accounts have no mail: no IMAP, SMTP or DAV (migration 061).
	// A mailbox account signs in only by its full address (above).
	if user.IsAdmin() || user.IsMailbox() {
		return nil, ErrInvalidCredentials
	}

	// Application passwords are tried first when the secret has their exact
	// shape — 16 letters, dashes optional. That check is free, and it spares a
	// bcrypt round on every single request from a device that uses one. CalDAV
	// clients re-authenticate on each PROPFIND, so "every single request" is
	// not a figure of speech.
	if len(NormalizeAppPassword(secret)) == appPasswordLen {
		ok, err := db.VerifyAppPassword(user.ID, secret)
		if err != nil {
			return nil, err
		}
		if ok {
			if user.Blocked() {
				return nil, ErrInvalidCredentials
			}
			db.TouchActive(user.ID)
			return user, nil
		}
	}

	// Blocked staff never reach the directory: a refused person's attempts
	// must not count against their directory account.
	if user.FromDirectory() && user.Blocked() {
		return nil, ErrInvalidCredentials
	}
	if err := db.CheckUserPassword(user, secret); err != nil {
		return nil, err
	}
	// A blocked user is refused on every protocol, with the same answer as a
	// wrong password (stage 2, docs/server-admin-split-plan.md).
	if user.Blocked() {
		return nil, ErrInvalidCredentials
	}
	db.TouchActive(user.ID)
	return user, nil
}

// UserByMailboxAddress is the account an address-shaped login names: the
// owner of the mailbox at that address, if the mailbox has no sign-in of
// its own (a mailbox «для себя»). People type the address they read their
// mail at, not the account name behind it (owner, 2026-11-29).
func (db *DB) UserByMailboxAddress(addr string) (*models.User, error) {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(addr)), "@")
	if !ok || local == "" || domain == "" {
		return nil, ErrInvalidCredentials
	}
	d, err := db.GetDomainByName(domain)
	if err != nil || d == nil || !d.Verified {
		return nil, ErrInvalidCredentials
	}
	mb, err := db.GetMailbox(d.ID, local)
	if err != nil || mb == nil || mb.PrincipalID != 0 {
		return nil, ErrInvalidCredentials
	}
	return db.GetUserByID(mb.UserID)
}

// errNotOrgDomain: the login's domain belongs to no organization.
var errNotOrgDomain = errors.New("not an organization's domain")

// userByOrgLogin resolves an address-shaped login on an organization's
// domain: the owner of the mailbox at that address, or the member of staff
// whose directory login (UPN) it is. errNotOrgDomain if the domain is not an
// organization's — the caller then goes on the old way.
func (db *DB) userByOrgLogin(login string) (*models.User, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	_, domain, ok := strings.Cut(login, "@")
	if !ok || domain == "" {
		return nil, errNotOrgDomain
	}
	d, err := db.GetDomainByName(domain)
	if err != nil || d.OrganizationID == 0 {
		return nil, errNotOrgDomain
	}
	if u, err := db.UserByMailboxAddress(login); err == nil {
		return u, nil
	}
	var id int64
	err = db.QueryRow(`SELECT id FROM users WHERE dir_login = $1 AND dir_org_id = $2`, login, d.OrganizationID).Scan(&id)
	if err != nil {
		return nil, ErrInvalidCredentials
	}
	return db.GetUserByID(id)
}

// UserByLogin resolves the login of the web and desktop sign-in: the account
// name, or the address of one of the account's own mailboxes.
func (db *DB) UserByLogin(login string) (*models.User, error) {
	if strings.Contains(login, "@") {
		u, err := db.userByOrgLogin(login)
		if err != errNotOrgDomain {
			return u, err
		}
	}
	u, err := db.GetUserByUsername(login)
	if err == nil || !strings.Contains(login, "@") {
		return u, err
	}
	if u, err := db.UserByMailboxAddress(login); err == nil {
		return u, nil
	}
	// As the protocols do: an address names the user of its local part. The
	// clients fill the login with the whole address now.
	local, _, _ := strings.Cut(login, "@")
	return db.GetUserByUsername(local)
}
