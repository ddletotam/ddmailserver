package db

import (
	"fmt"
	"github.com/ddletotam/ddmailserver/internal/models"
	"log"

	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// BotNotice is a message for a person, delivered by the Telegram bot.
type BotNotice struct {
	ID       int64  `json:"id"`
	TgUserID int64  `json:"tg_user_id"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
}

// notifyUserOnce queues a notice for the Telegram account of userID, unless a
// notice of the same kind was queued for it within the last window ms. Users
// without a Telegram link are skipped silently.
func notifyUserOnce(q querier, userID int64, kind, text string, window int64) error {
	now := timeutil.Now()
	// The cabinet banner and the letter (user_notices), once per window;
	// then the bot, if the user has Telegram linked.
	res, err := q.Exec(`
		INSERT INTO user_notices (user_id, kind, text, created_at)
		SELECT $1::integer, $2::varchar, $3::text, $4::bigint WHERE NOT EXISTS (
			SELECT 1 FROM user_notices n WHERE n.user_id = $1::integer AND n.kind = $2::varchar AND n.created_at > $5::bigint)`,
		userID, kind, text, now, now-window)
	if err != nil {
		return fmt.Errorf("queue notice %s for user %d: %w", kind, userID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // told within the window
	}
	_, err = q.Exec(`
		INSERT INTO bot_notices (tg_user_id, kind, text, created_at)
		SELECT l.tg_user_id, $2::varchar, $3::text, $4::bigint FROM telegram_links l
		WHERE l.user_id = $1`,
		userID, kind, text, now)
	if err != nil {
		return fmt.Errorf("queue notice %s for user %d: %w", kind, userID, err)
	}
	return nil
}

// PendingBotNotices returns up to limit notices the bot has not delivered yet.
func (db *DB) PendingBotNotices(limit int) ([]BotNotice, error) {
	rows, err := db.Query(`SELECT id, tg_user_id, kind, text FROM bot_notices
		WHERE sent_at IS NULL ORDER BY id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("pending notices: %w", err)
	}
	defer rows.Close()
	out := []BotNotice{}
	for rows.Next() {
		var n BotNotice
		if err := rows.Scan(&n.ID, &n.TgUserID, &n.Kind, &n.Text); err != nil {
			return nil, fmt.Errorf("pending notices: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkBotNoticeSent records that the bot delivered (or gave up on) a notice.
func (db *DB) MarkBotNoticeSent(id int64) error {
	if _, err := db.Exec(`UPDATE bot_notices SET sent_at = $2 WHERE id = $1 AND sent_at IS NULL`, id, timeutil.Now()); err != nil {
		return fmt.Errorf("mark notice %d: %w", id, err)
	}
	return nil
}

// SetAdminTg sets the Telegram ids of the service administrators (table
// service_admins): they are told of autostops, the sign-up ceiling, stopped
// lists, held spam and blacklisted IPs.
func (db *DB) SetAdminTg(ids []int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.Exec(`DELETE FROM service_admins`); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`INSERT INTO service_admins (tg_user_id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// notifyAdmins queues text for every administrator, once per window for the
// same kind (put the subject into it: "send_stopped:42"). A failure is only
// logged: the event itself must not fail over a notice.
func notifyAdmins(q querier, kind, text string, window int64) {
	now := timeutil.Now()
	kind = "admin:" + kind
	if len(kind) > 80 {
		kind = kind[:80]
	}
	if _, err := q.Exec(`
		INSERT INTO bot_notices (tg_user_id, kind, text, created_at)
		SELECT a.tg_user_id, $1::varchar, $2::text, $3::bigint FROM service_admins a WHERE NOT EXISTS (
			SELECT 1 FROM bot_notices n WHERE n.tg_user_id = a.tg_user_id AND n.kind = $1::varchar AND n.created_at > $4::bigint)`,
		kind, "🛡 "+text, now, now-window); err != nil {
		log.Printf("admin notice %s: %v", kind, err)
	}
}

// NotifyAdmins is notifyAdmins outside a transaction.
func (db *DB) NotifyAdmins(kind, text string, window int64) { notifyAdmins(db, kind, text, window) }

// UserNotice is a service notice shown on the cabinet pages and mailed.
type UserNotice struct {
	ID        int64
	UserID    int64
	Kind      string
	Text      string
	CreatedAt int64
}

// UnreadNotices returns the user's notices not dismissed yet, newest first.
func (db *DB) UnreadNotices(userID int64) ([]UserNotice, error) {
	rows, err := db.Query(`SELECT id, user_id, kind, text, created_at FROM user_notices
		WHERE user_id = $1 AND read_at = 0 ORDER BY id DESC LIMIT 10`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserNotice
	for rows.Next() {
		var n UserNotice
		if err := rows.Scan(&n.ID, &n.UserID, &n.Kind, &n.Text, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DismissNotice hides a notice of the user from the cabinet pages.
func (db *DB) DismissNotice(userID, id int64) error {
	_, err := db.Exec(`UPDATE user_notices SET read_at = $3 WHERE id = $1 AND user_id = $2 AND read_at = 0`,
		id, userID, timeutil.Now())
	return err
}

// UnmailedNotices returns notices not mailed yet, oldest first.
func (db *DB) UnmailedNotices(limit int) ([]UserNotice, error) {
	rows, err := db.Query(`SELECT id, user_id, kind, text, created_at FROM user_notices
		WHERE mailed_at = 0 ORDER BY id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserNotice
	for rows.Next() {
		var n UserNotice
		if err := rows.Scan(&n.ID, &n.UserID, &n.Kind, &n.Text, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkNoticeMailed records that the notice's letter went (or has nowhere to
// go — mailed_at is set either way, so it is not retried forever).
func (db *DB) MarkNoticeMailed(id int64) error {
	_, err := db.Exec(`UPDATE user_notices SET mailed_at = $2 WHERE id = $1`, id, timeutil.Now())
	return err
}

// NoticeMailbox is the user's own mailbox a notice letter goes to: the one on
// the service domain named after the user, else any own mailbox («для себя»).
func (db *DB) NoticeMailbox(userID int64) (*models.Mailbox, *models.Domain, error) {
	var mbID, domID int64
	err := db.QueryRow(`SELECT m.id, m.domain_id FROM mailboxes m JOIN domains d ON d.id = m.domain_id JOIN users u ON u.id = m.user_id
		WHERE m.user_id = $1 AND m.principal_id IS NULL AND m.enabled AND d.verified
		ORDER BY (m.local_part = u.username) DESC, m.id LIMIT 1`, userID).Scan(&mbID, &domID)
	if err != nil {
		return nil, nil, err
	}
	mb, err := db.GetMailboxByID(mbID)
	if err != nil {
		return nil, nil, err
	}
	d, err := db.GetDomainByID(domID)
	return mb, d, err
}
