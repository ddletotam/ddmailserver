package db

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestLoginByOwnMailboxAddress(t *testing.T) {
	d, raw, uid := billingEnv(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("Secret123"), bcrypt.MinCost)
	if _, err := raw.Exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, uid, string(hash)); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("zzlogin%d.test", time.Now().UnixNano())
	var domID int64
	if err := raw.QueryRow(`INSERT INTO domains (domain, user_id, enabled, created_at, verified) VALUES ($1, $2, true, 0, true) RETURNING id`,
		name, uid).Scan(&domID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM domains WHERE id = $1`, domID) })
	if _, err := raw.Exec(`INSERT INTO mailboxes (user_id, domain_id, local_part, enabled, created_at) VALUES ($1, $2, 'dd', true, 0)`, uid, domID); err != nil {
		t.Fatal(err)
	}
	addr := "DD@" + name
	u, err := d.UserByLogin(addr)
	if err != nil || u.ID != uid {
		t.Fatalf("UserByLogin(%s) = %v, %v", addr, u, err)
	}
	if u, err := d.AuthenticateProtocol(addr, "Secret123"); err != nil || u.ID != uid {
		t.Fatalf("IMAP login by address: %v, %v", u, err)
	}
	if _, err := d.AuthenticateProtocol(addr, "wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := d.UserByLogin("nobody@" + name); err == nil {
		t.Fatal("an address without a mailbox signed in")
	}
}
