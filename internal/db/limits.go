package db

import (
	"database/sql"
	"errors"
	"fmt"
	"github.com/ddletotam/ddmailserver/internal/addrlist"
	"log"
	"strconv"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Server limits (stage 6, docs/server-admin-split-plan.md). All are off by
// default — switching one on, and its number, is the administrator's
// deliberate act. Stored in system_settings; 0 or absent = off.
const (
	SettingLimitMailboxQuotaMB   = "limit_mailbox_quota_mb"  // size of a mailbox with its own account
	SettingLimitSendPerHour      = "limit_send_per_hour"     // messages queued per sender per hour
	SettingLimitExternalAccounts = "limit_external_accounts" // connected accounts per user
)

// LimitSettings lists the limit keys the admin page edits.
var LimitSettings = []string{SettingLimitMailboxQuotaMB, SettingLimitSendPerHour, SettingLimitExternalAccounts}

var (
	ErrAccountLimit = errors.New("connected accounts limit reached")
	ErrSendLimit    = errors.New("sending limit reached")
	// ErrRecipientLimit is a kind of ErrSendLimit: too many different
	// recipients today. Callers that only know ErrSendLimit still refuse it.
	ErrRecipientLimit = fmt.Errorf("daily recipients limit reached: %w", ErrSendLimit)
	// ErrSendStopped is a kind of ErrSendLimit: sending is stopped for the day
	// because too much of the account's mail went to addresses that don't exist.
	ErrSendStopped = fmt.Errorf("sending stopped after undeliverable mail: %w", ErrSendLimit)
)

// Free tier of the sign-up service (docs/lunlun-bot-plan.md, decided
// 2026-11-27): an account signed up through the Telegram bot. Spammers write
// to many different addresses, people to a few — so different recipients per
// day are limited along with messages. A fresh account gets half of both for
// its first week.
const (
	FreeSendPerDay       = 50
	FreeRecipientsPerDay = 20
	FreeWarmupDays       = 7
	FreeQuotaMB          = 1024
	// FreeBounceStop: this many messages in 24 hours that came back «no such
	// mailbox / no such domain» stop a free account's sending — the mark of
	// mail sent to a bought or harvested list.
	FreeBounceStop = 5
	// Raised limits of the paid FeatureSendLimits — far above what a person
	// sends, far below a mailing.
	PaidSendPerDay       = 300
	PaidRecipientsPerDay = 100
)

// freeTierSince returns when userID signed up through the bot, or 0 when the
// account is not on the free tier (made by an administrator, a mailbox, ...).
func freeTierSince(q querier, userID int64) (int64, error) {
	var created sql.NullInt64
	err := q.QueryRow(`SELECT u.created_at FROM telegram_links l JOIN users u ON u.id = l.user_id
		WHERE l.user_id = $1`, userID).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("free tier of user %d: %w", userID, err)
	}
	if !created.Valid || created.Int64 == 0 {
		return 1, nil // on the free tier, sign-up time unknown: no warm-up
	}
	return created.Int64, nil
}

// billingOwner returns who pays for userID: the owner of the mailbox when
// userID is a mailbox's own account, else userID itself. Limits, space and
// paid features of a service user cover all their mailboxes.
func billingOwner(q querier, userID int64) (int64, error) {
	var owner int64
	err := q.QueryRow(`SELECT user_id FROM mailboxes WHERE principal_id = $1`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return userID, nil
	}
	if err != nil {
		return 0, fmt.Errorf("owner of user %d: %w", userID, err)
	}
	return owner, nil
}

// ownedUsers is the SQL set of user ids whose mail belongs to owner $1: the
// owner and the own accounts of the owner's mailboxes.
const ownedUsers = `(SELECT $1::integer UNION SELECT principal_id FROM mailboxes WHERE user_id = $1 AND principal_id IS NOT NULL)`

// freeTierLimits: messages and different recipients a free account may send
// per 24 hours, halved during the warm-up week.
func freeTierLimits(since, now int64) (msgs, rcpts int) {
	msgs, rcpts = FreeSendPerDay, FreeRecipientsPerDay
	if since > 1 && now-since < FreeWarmupDays*24*3600*1000 {
		msgs, rcpts = msgs/2, rcpts/2
	}
	return msgs, rcpts
}

// recipientAddrs extracts lower-cased addresses from To/Cc/Bcc header values
// exactly as sending does (addrlist.Split): counted differently, a crafted
// list would be one recipient for the limit and many for delivery.
func recipientAddrs(fields ...string) []string {
	var out []string
	for _, f := range fields {
		for _, a := range addrlist.Split(f) {
			out = append(out, strings.ToLower(a))
		}
	}
	return out
}

// checkFreeTierSend: a free account may queue msg only within its daily
// limits of messages and different recipients.
func checkFreeTierSend(q querier, msg *models.OutboxMessage) error {
	owner, err := billingOwner(q, msg.UserID)
	if err != nil {
		return err
	}
	since, err := freeTierSince(q, owner)
	if err != nil || since == 0 {
		return err
	}
	now := timeutil.Now()

	// Autostop applies to every account of the service, paid or not: a paid
	// feature must never buy a way around spam protection.
	bounced, err := failuresToday(q, owner, now)
	if err != nil {
		return err
	}
	if bounced >= FreeBounceStop {
		if err := notifyUserOnce(q, owner, "send_stopped", fmt.Sprintf(
			"Отправка писем с вашего адреса остановлена на сутки: %d писем за последние 24 часа вернулись — таких адресов не существует. "+
				"Так бывает при рассылке по чужим или устаревшим спискам адресов. Проверьте адреса получателей.", bounced),
			24*3600*1000); err != nil {
			log.Printf("free tier: %v", err)
		}
		var login string
		_ = q.QueryRow(`SELECT username FROM users WHERE id = $1`, owner).Scan(&login)
		notifyAdmins(q, fmt.Sprintf("send_stopped:%d", owner), fmt.Sprintf(
			"Автостоп: у %s (id %d) за сутки %d недоставленных или отклонённых адресов — отправка остановлена на сутки.",
			login, owner, bounced), 24*3600*1000)
		return ErrSendStopped
	}

	maxMsgs, maxRcpts := freeTierLimits(since, now)
	warm := since <= 1 || now-since >= FreeWarmupDays*24*3600*1000
	// Raised limits only after the warm-up week: a fresh account that pays at
	// once is exactly what a bulk sender looks like.
	if paid, err := hasEntitlement(q, owner, FeatureSendLimits); err != nil {
		return err
	} else if paid && warm {
		// Raised limits, not none: an ordinary person never reaches them, a
		// bulk sender does.
		maxMsgs, maxRcpts = PaidSendPerDay, PaidRecipientsPerDay
	}
	rows, err := q.Query(`SELECT to_addr, COALESCE(cc, ''), COALESCE(bcc, '') FROM outbox_messages
		WHERE user_id IN `+ownedUsers+` AND created_at > $2`, owner, now-24*3600*1000)
	if err != nil {
		return fmt.Errorf("today's sending: %w", err)
	}
	defer rows.Close()
	sent := 0
	seen := map[string]bool{}
	for rows.Next() {
		var to, cc, bcc string
		if err := rows.Scan(&to, &cc, &bcc); err != nil {
			return fmt.Errorf("today's sending: %w", err)
		}
		sent++
		for _, a := range recipientAddrs(to, cc, bcc) {
			seen[a] = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("today's sending: %w", err)
	}
	if sent >= maxMsgs {
		return ErrSendLimit
	}
	for _, a := range recipientAddrs(msg.To, msg.Cc, msg.Bcc) {
		seen[a] = true
	}
	if len(seen) > maxRcpts {
		return ErrRecipientLimit
	}
	return nil
}

// FreeTierOverQuota: a free account's storage has reached the free quota.
func (db *DB) FreeTierOverQuota(userID int64) (bool, error) {
	sp, err := db.SpaceOf(userID)
	if err != nil || sp.QuotaBytes == 0 {
		return false, err
	}
	used := sp.MailBytes
	if db.filesBytes != nil {
		owner, err := billingOwner(db, userID)
		if err != nil {
			return false, err
		}
		used += db.filesBytes(owner) // the space is shared with lunlun.io
	}
	return used >= sp.QuotaBytes, nil
}

// SetFilesBytes sets where the bytes a user's files take in lunlun.io come
// from; the space is one for mail and files (docs/lunlun-bot-plan.md).
func (db *DB) SetFilesBytes(f func(userID int64) int64) { db.filesBytes = f }

// FilesBytes is what the user's files take in lunlun.io; 0 without the link.
func (db *DB) FilesBytes(userID int64) int64 {
	if db.filesBytes == nil {
		return 0
	}
	return db.filesBytes(userID)
}

func limitValue(q querier, key string) (int64, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM system_settings WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("limit %s: %w", key, err)
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, nil
	}
	return n, nil
}

// Limit returns a limit's value; 0 — off.
func (db *DB) Limit(key string) (int64, error) { return limitValue(db, key) }

// checkAccountLimit: one more connected account for userID would exceed the
// limit.
func checkAccountLimit(q querier, userID int64) error {
	// The free tier connects other mailboxes on the server only with the
	// paid feature; in the DDMail app it can connect them for free.
	if since, err := freeTierSince(q, userID); err != nil {
		return err
	} else if since != 0 {
		paid, err := hasEntitlement(q, userID, FeatureExternalAccounts)
		if err != nil {
			return err
		}
		if !paid {
			return ErrAccountLimit
		}
	}
	limit, err := limitValue(q, SettingLimitExternalAccounts)
	if err != nil || limit == 0 {
		return err
	}
	var n int64
	if err := q.QueryRow(`SELECT COUNT(*) FROM accounts WHERE user_id = $1`, userID).Scan(&n); err != nil {
		return fmt.Errorf("count accounts: %w", err)
	}
	if n >= limit {
		return ErrAccountLimit
	}
	return nil
}

// checkSendLimit: the sender has queued the limit's worth of messages in the
// last hour, or — on the free tier — is past its daily limits.
func checkSendLimit(q querier, msg *models.OutboxMessage) error {
	if err := checkFreeTierSend(q, msg); err != nil {
		return err
	}
	userID := msg.UserID
	limit, err := limitValue(q, SettingLimitSendPerHour)
	if err != nil || limit == 0 {
		return err
	}
	// Per owner with its separate-login mailboxes: per mailbox, each extra
	// mailbox was another hour's worth.
	owner, err := billingOwner(q, userID)
	if err != nil {
		return err
	}
	var n int64
	if err := q.QueryRow(`SELECT COUNT(*) FROM outbox_messages WHERE user_id IN `+ownedUsers+` AND created_at > $2`,
		owner, timeutil.Now()-3600*1000).Scan(&n); err != nil {
		return fmt.Errorf("count sent: %w", err)
	}
	if n >= limit {
		return ErrSendLimit
	}
	return nil
}

// MailboxOverQuota: the storage of a mailbox's own account has reached the
// mailbox quota. Old-style mailboxes (mail stored with the owner) are not
// counted here — the owner's storage holds more than that mailbox.
func (db *DB) MailboxOverQuota(principalID int64) (bool, error) {
	limit, err := limitValue(db, SettingLimitMailboxQuotaMB)
	if err != nil || limit == 0 || principalID == 0 {
		return false, err
	}
	var used int64
	if err := db.QueryRow(`SELECT COALESCE(SUM(size), 0) FROM messages WHERE user_id = $1`, principalID).Scan(&used); err != nil {
		return false, fmt.Errorf("mailbox usage: %w", err)
	}
	return used >= limit*1024*1024, nil
}

// autostopReasons: failures that count toward the autostop — the address does
// not exist, or the receiving server refused the message (spam, policy).
var autostopReasons = map[string]bool{
	"mailbox_unavailable": true, "domain_not_found": true, "no_mail_domain": true, "rejected": true,
}

// RecordSendFailures records the recipients a message of userID could not be
// delivered to for good (address → outbox.Reason*), under the billing owner.
func (db *DB) RecordSendFailures(userID int64, failures map[string]string) error {
	owner, err := billingOwner(db, userID)
	if err != nil {
		return err
	}
	now := timeutil.Now()
	for addr, reason := range failures {
		if !autostopReasons[reason] {
			continue
		}
		if _, err := db.Exec(`INSERT INTO send_failures (user_id, address, reason, created_at) VALUES ($1, $2, $3, $4)`,
			owner, strings.ToLower(addr), reason, now); err != nil {
			return fmt.Errorf("record send failure: %w", err)
		}
	}
	return nil
}

// SendStopped: userID's billing owner is under the autostop now — messages
// already queued wait too, or a spammer's backlog would still go out.
func (db *DB) SendStopped(userID int64) (bool, error) {
	owner, err := billingOwner(db, userID)
	if err != nil {
		return false, err
	}
	since, err := freeTierSince(db, owner)
	if err != nil || since == 0 {
		return false, err
	}
	n, err := failuresToday(db, owner, timeutil.Now())
	if err != nil {
		return false, err
	}
	return n >= FreeBounceStop, nil
}

// FreeComplaintStop: complaints of recipients in 24 hours that count as a
// full autostop — a complaint weighs FreeBounceStop/FreeComplaintStop
// undeliverable addresses.
const FreeComplaintStop = 2

// failuresToday is the autostop count of owner for the last 24 hours:
// undeliverable or refused addresses, plus complaints weighted so that
// FreeComplaintStop of them reach FreeBounceStop.
func failuresToday(q querier, owner, now int64) (int, error) {
	var addrs, complaints int
	if err := q.QueryRow(`SELECT
		(SELECT COUNT(DISTINCT address) FROM send_failures WHERE user_id = $1 AND created_at > $2 AND reason <> 'complaint'),
		(SELECT COUNT(*) FROM send_failures WHERE user_id = $1 AND created_at > $2 AND reason = 'complaint')`,
		owner, now-24*3600*1000).Scan(&addrs, &complaints); err != nil {
		return 0, fmt.Errorf("undeliverable mail: %w", err)
	}
	return addrs + (complaints*FreeBounceStop+FreeComplaintStop-1)/FreeComplaintStop, nil
}

// ComplaintOnMessage records a complaint from a feedback loop about the
// message with Message-ID mid sent by a user of this server. Returns false
// when no such message went out from here.
func (db *DB) ComplaintOnMessage(mid string) (bool, error) {
	mid = strings.Trim(strings.TrimSpace(mid), "<>")
	if mid == "" {
		return false, nil
	}
	var userID int64
	err := db.QueryRow(`SELECT user_id FROM outbox_messages WHERE message_id = $1 ORDER BY id DESC LIMIT 1`, mid).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, err := billingOwner(db, userID)
	if err != nil {
		return false, err
	}
	res, err := db.Exec(`INSERT INTO send_failures (user_id, address, reason, created_at)
		SELECT $1::int, $2::varchar, 'complaint', $3::bigint WHERE NOT EXISTS (
			SELECT 1 FROM send_failures WHERE user_id = $1::int AND address = $2::varchar AND reason = 'complaint')`,
		owner, "complaint:"+mid, timeutil.Now())
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return true, nil // the same complaint again
	}
	var login string
	_ = db.QueryRow(`SELECT username FROM users WHERE id = $1`, owner).Scan(&login)
	notifyAdmins(db, fmt.Sprintf("complaint:%d", owner), fmt.Sprintf(
		"Жалоба на спам от почтового сервиса на письмо пользователя %s (id %d). %d жалобы за сутки останавливают его отправку.",
		login, owner, FreeComplaintStop), 3600*1000)
	return true, nil
}

// NotifyOutgoingSpam tells the sender and the administrators that a message
// was held as spam.
func (db *DB) NotifyOutgoingSpam(userID int64, subject, why string) {
	owner, err := billingOwner(db, userID)
	if err != nil {
		return
	}
	if err := notifyUserOnce(db, owner, "outgoing_spam", fmt.Sprintf(
		"Письмо «%s» не отправлено: оно похоже на спам (%s). Если это ошибка — перепишите письмо проще; "+
			"несколько таких писем подряд остановят отправку на сутки.", subject, why), 3600*1000); err != nil {
		log.Printf("outgoing spam notice: %v", err)
	}
	var login string
	_ = db.QueryRow(`SELECT username FROM users WHERE id = $1`, owner).Scan(&login)
	notifyAdmins(db, fmt.Sprintf("outgoing_spam:%d", owner), fmt.Sprintf(
		"Задержано как спам письмо %s (id %d): «%s» — %s", login, owner, subject, why), 3600*1000)
}

// ExternalAccountsPaid: userID may use its connected mailboxes — a user of
// the server, or a sign-up service user with «Другие ящики» working.
func (db *DB) ExternalAccountsPaid(userID int64) (bool, error) {
	owner, err := billingOwner(db, userID)
	if err != nil {
		return false, err
	}
	since, err := freeTierSince(db, owner)
	if err != nil || since == 0 {
		return err == nil, err
	}
	return hasEntitlement(db, owner, FeatureExternalAccounts)
}

// OrganizerPaid: userID may use calendars, address books and tasks — a user
// of the server, or a sign-up service user with «Органайзер» working
// (owner, 2026-11-30: the free tier is mail only).
func (db *DB) OrganizerPaid(userID int64) (bool, error) {
	owner, err := billingOwner(db, userID)
	if err != nil {
		return false, err
	}
	since, err := freeTierSince(db, owner)
	if err != nil || since == 0 {
		return err == nil, err
	}
	return hasEntitlement(db, owner, FeatureOrganizer)
}
