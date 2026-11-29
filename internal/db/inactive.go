package db

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Inactive free mailboxes (docs/lunlun-bot-plan.md, решение владельца
// 2026-11-29): a sign-up service user who has not signed in anywhere for
// InactiveAfter has the space freed — attachments and the original files of
// letters are deleted, the mailbox and the text of every letter stay; files
// in lunlun.io are not touched. Warned a month and a week before.

const (
	InactiveAfter = int64(365) * 24 * 3600 * 1000
	inactiveMonth = int64(30) * 24 * 3600 * 1000
	inactiveWeek  = int64(7) * 24 * 3600 * 1000
	touchEvery    = time.Hour
)

// activity throttles TouchActive to one write per user per touchEvery.
type activity struct {
	mu   sync.Mutex
	seen map[int64]time.Time
}

// TouchActive records that userID signed in or used the service now: any
// protocol, the app, the cabinet, the bot.
func (db *DB) TouchActive(userID int64) {
	if userID <= 0 {
		return
	}
	db.act.mu.Lock()
	if db.act.seen == nil {
		db.act.seen = map[int64]time.Time{}
	}
	if time.Since(db.act.seen[userID]) < touchEvery {
		db.act.mu.Unlock()
		return
	}
	db.act.seen[userID] = time.Now()
	db.act.mu.Unlock()
	if _, err := db.Exec(`UPDATE users SET last_active_at = $2 WHERE id = $1`, userID, timeutil.Now()); err != nil {
		log.Printf("activity of user %d: %v", userID, err)
	}
}

// SweepInactive warns and frees the space of inactive service users.
// Returns how many had their space freed.
func (db *DB) SweepInactive() (int, error) {
	now := timeutil.Now()
	// The owner is active if any of its separate-login mailboxes is.
	rows, err := db.Query(`SELECT l.user_id, u.space_freed_at,
		(SELECT MAX(x.last_active_at) FROM users x WHERE x.id = l.user_id
			OR x.id IN (SELECT principal_id FROM mailboxes WHERE user_id = l.user_id AND principal_id IS NOT NULL))
		FROM telegram_links l JOIN users u ON u.id = l.user_id WHERE NOT l.banned`)
	if err != nil {
		return 0, fmt.Errorf("inactive users: %w", err)
	}
	type cand struct{ id, freed, last int64 }
	var cs []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.freed, &c.last); err == nil {
			cs = append(cs, c)
		}
	}
	rows.Close()
	freed := 0
	for _, c := range cs {
		idle := now - c.last
		if idle < InactiveAfter-inactiveMonth || c.freed > c.last {
			continue // active, or already freed in this idle spell
		}
		due := time.UnixMilli(c.last + InactiveAfter).In(time.FixedZone("MSK", 3*3600)).Format("02.01.2006")
		switch {
		case idle >= InactiveAfter:
			if err := db.freeSpace(c.id, now); err != nil {
				log.Printf("inactive: free space of user %d: %v", c.id, err)
				continue
			}
			freed++
			_ = notifyUserOnce(db, c.id, "space_freed",
				"Вы не заходили в почту больше года, поэтому место освобождено: вложения и исходные файлы писем удалены. "+
					"Ящик и текст всех писем сохранены, файлы в lunlun.io не тронуты. Почта продолжает приходить.", 60*24*3600*1000)
		case idle >= InactiveAfter-inactiveWeek:
			_ = notifyUserOnce(db, c.id, "inactive_week",
				"Вы почти год не заходили в почту. "+due+" место освободится: вложения и исходные файлы писем будут удалены, "+
					"ящик и текст писем останутся. Чтобы этого не было, просто войдите — в приложение, почтовую программу или кабинет.", 60*24*3600*1000)
		default:
			_ = notifyUserOnce(db, c.id, "inactive_month",
				"Вы давно не заходили в почту. Если не войти до "+due+", место освободится: вложения и исходные файлы писем "+
					"будут удалены, ящик и текст писем останутся. Достаточно один раз войти — в приложение, почтовую программу или кабинет.", 60*24*3600*1000)
		}
	}
	return freed, nil
}

// freeSpace deletes the attachments and original files of the owner's
// letters (and of its separate-login mailboxes), keeping their text.
func (db *DB) freeSpace(owner, now int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.Exec(`DELETE FROM attachments WHERE message_id IN (SELECT id FROM messages WHERE user_id IN `+ownedUsers+`)`, owner); err != nil {
		return fmt.Errorf("attachments: %w", err)
	}
	if _, err := tx.Exec(`UPDATE messages SET raw_email = NULL, attachments = 0,
		size = COALESCE(octet_length(body), 0) + COALESCE(octet_length(body_html), 0)
		WHERE user_id IN `+ownedUsers+` AND (raw_email IS NOT NULL OR attachments > 0)`, owner); err != nil {
		return fmt.Errorf("letters: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM outbox_attachments WHERE outbox_message_id IN (
		SELECT id FROM outbox_messages WHERE user_id IN `+ownedUsers+` AND status IN ('sent', 'failed'))`, owner); err != nil {
		return fmt.Errorf("sent attachments: %w", err)
	}
	if _, err := tx.Exec(`UPDATE outbox_messages SET raw_email = NULL WHERE user_id IN `+ownedUsers+` AND status IN ('sent', 'failed')`, owner); err != nil {
		return fmt.Errorf("sent letters: %w", err)
	}
	if _, err := tx.Exec(`UPDATE users SET space_freed_at = $2 WHERE id = $1`, owner, now); err != nil {
		return err
	}
	var login string
	_ = tx.QueryRow(`SELECT username FROM users WHERE id = $1`, owner).Scan(&login)
	notifyAdmins(tx, fmt.Sprintf("space_freed:%d", owner), fmt.Sprintf("Освобождено место неактивного (год без входа) пользователя %s (id %d).", login, owner), 24*3600*1000)
	return tx.Commit()
}
