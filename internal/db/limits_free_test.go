package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
	"github.com/ddletotam/ddmailserver/migrations"
)

func TestRecipientAddrs(t *testing.T) {
	got := recipientAddrs(`"Вася" <Vasya@Example.com>, petya@example.com`, "", "bad <x@y.z")
	// As sending reads it (addrlist.Split): an unclosed bracket stays as is.
	want := []string{"vasya@example.com", "petya@example.com", "bad <x@y.z"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("recipientAddrs = %v, want %v", got, want)
	}
	// A crafted list is counted as delivered: each entry's first <...>.
	if got := recipientAddrs(`<n1@x.test> <friend@y.test>, <n2@x.test> <friend@y.test>`); fmt.Sprint(got) != "[n1@x.test n2@x.test]" {
		t.Fatalf("crafted list counted as %v", got)
	}
}

func TestFreeTierLimits(t *testing.T) {
	now := int64(100 * 24 * 3600 * 1000)
	if m, r := freeTierLimits(now-24*3600*1000, now); m != FreeSendPerDay/2 || r != FreeRecipientsPerDay/2 {
		t.Fatalf("first week: %d %d", m, r)
	}
	if m, r := freeTierLimits(now-8*24*3600*1000, now); m != FreeSendPerDay || r != FreeRecipientsPerDay {
		t.Fatalf("after warm-up: %d %d", m, r)
	}
}

func TestFreeTierSendLimits(t *testing.T) {
	dsn := os.Getenv("MAILSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("set MAILSERVER_TEST_DSN to a Postgres DSN to run DB integration tests")
	}
	raw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	d := &DB{DB: raw}
	if err := d.RunMigrations(context.Background(), migrations.FS()); err != nil {
		t.Fatal(err)
	}
	tag := time.Now().UnixNano()
	newUser := func(name string, signedUpAgo time.Duration) int64 {
		var id int64
		created := timeutil.Now() - signedUpAgo.Milliseconds()
		if err := raw.QueryRow(`INSERT INTO users (username, password_hash, recovery_key_hash, is_admin, created_at, updated_at)
			VALUES ($1, 'x', '', false, $2, $2) RETURNING id`, fmt.Sprintf("%s%d", name, tag), created).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	link := func(userID int64) {
		if _, err := raw.Exec(`INSERT INTO telegram_links (tg_user_id, user_id, terms_accepted_at, created_at) VALUES ($1, $2, 0, 0)`,
			tag%1_000_000_000+userID, userID); err != nil {
			t.Fatal(err)
		}
	}
	send := func(userID int64, to string) error {
		return d.CreateOutboxMessage(&models.OutboxMessage{UserID: userID, From: "a@b.c", To: to, Subject: "s", Status: "pending"})
	}

	// A fresh free account: 10 different recipients, 25 messages.
	fresh := newUser("zzfree", time.Hour)
	link(fresh)
	for i := 0; i < 10; i++ {
		if err := send(fresh, fmt.Sprintf("r%d@example.com", i)); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	if err := send(fresh, "r10@example.com"); !errors.Is(err, ErrRecipientLimit) || !errors.Is(err, ErrSendLimit) {
		t.Fatalf("11th recipient: %v", err)
	}
	for i := 10; i < 25; i++ { // the same recipients again are fine
		if err := send(fresh, "r1@example.com"); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	if err := send(fresh, "r1@example.com"); !errors.Is(err, ErrSendLimit) {
		t.Fatalf("26th message: %v", err)
	}

	// The paid feature lifts the free-tier limits — after the warm-up week only.
	if _, err := raw.Exec(`INSERT INTO subscriptions (user_id, feature, price, paid_until, status, created_at, updated_at) VALUES ($1, $2, 1, $3, 'active', 0, 0)`,
		fresh, FeatureSendLimits, timeutil.Now()+3600*1000); err != nil {
		t.Fatal(err)
	}
	if err := send(fresh, "someone-new@example.com"); !errors.Is(err, ErrSendLimit) {
		t.Fatalf("paid in the warm-up week: %v", err)
	}
	if _, err := raw.Exec(`UPDATE users SET created_at = $2 WHERE id = $1`, fresh, timeutil.Now()-8*24*3600*1000); err != nil {
		t.Fatal(err)
	}
	if err := send(fresh, "someone-new@example.com"); err != nil {
		t.Fatalf("with send_limits paid: %v", err)
	}
	// ... but raised, not removed.
	for i := 0; i < PaidRecipientsPerDay; i++ {
		_ = send(fresh, fmt.Sprintf("bulk%d@example.com", i))
	}
	if err := send(fresh, "one-more@example.com"); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("paid account past %d recipients: %v", PaidRecipientsPerDay, err)
	}
	_, _ = raw.Exec(`DELETE FROM subscriptions WHERE user_id = $1`, fresh)

	// After the warm-up week: the full 20 recipients.
	old := newUser("zzfreeold", 10*24*time.Hour)
	link(old)
	for i := 0; i < 20; i++ {
		if err := send(old, fmt.Sprintf("r%d@example.com", i)); err != nil {
			t.Fatalf("old account, message %d: %v", i, err)
		}
	}
	if err := send(old, "r20@example.com"); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("old account, 21st recipient: %v", err)
	}

	// Not signed up through the bot: no free-tier limits.
	admin := newUser("zzplain", time.Hour)
	for i := 0; i < 30; i++ {
		if err := send(admin, fmt.Sprintf("r%d@example.com", i)); err != nil {
			t.Fatalf("plain account, message %d: %v", i, err)
		}
	}

	// Mail to addresses that don't exist stops sending and tells the user once.
	bouncy := newUser("zzbouncy", 10*24*time.Hour)
	link(bouncy)
	sentFolder, err := d.GetOrCreateLocalFolder(bouncy, "Sent", "sent")
	if err != nil {
		t.Fatal(err)
	}
	// One message to FreeBounceStop dead addresses is FreeBounceStop failures.
	dead := map[string]string{}
	for i := 0; i < FreeBounceStop; i++ {
		dead[fmt.Sprintf("dead%d@example.com", i)] = "mailbox_unavailable"
	}
	dead["slow@example.com"] = "temporary" // not counted
	if err := d.RecordSendFailures(bouncy, dead); err != nil {
		t.Fatal(err)
	}
	_ = sentFolder
	for i := 0; i < 2; i++ {
		if err := send(bouncy, "ok@example.com"); !errors.Is(err, ErrSendStopped) || !errors.Is(err, ErrSendLimit) {
			t.Fatalf("after bounces, try %d: %v", i, err)
		}
	}
	// Paying for raised limits does not lift the autostop.
	if _, err := raw.Exec(`INSERT INTO subscriptions (user_id, feature, price, paid_until, status, created_at, updated_at) VALUES ($1, $2, 1, $3, 'active', 0, 0)`,
		bouncy, FeatureSendLimits, timeutil.Now()+3600*1000); err != nil {
		t.Fatal(err)
	}
	if err := send(bouncy, "ok@example.com"); !errors.Is(err, ErrSendStopped) {
		t.Fatalf("paid account after bounces: %v", err)
	}
	_, _ = raw.Exec(`DELETE FROM subscriptions WHERE user_id = $1`, bouncy)
	var notices int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM bot_notices WHERE tg_user_id = $1 AND kind = 'send_stopped'`,
		tag%1_000_000_000+bouncy).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("send_stopped notices = %d, %v (want exactly one)", notices, err)
	}
	pending, err := d.PendingBotNotices(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range pending {
		if n.TgUserID == tag%1_000_000_000+bouncy {
			if err := d.MarkBotNoticeSent(n.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	if c, err := d.OutboundClass(fresh); err != nil || c != OutboundFree {
		t.Fatalf("OutboundClass(free) = %q, %v", c, err)
	}
	if c, err := d.OutboundClass(admin); err != nil || c != "" {
		t.Fatalf("OutboundClass(plain) = %q, %v", c, err)
	}
	if _, err := raw.Exec(`INSERT INTO subscriptions (user_id, feature, price, paid_until, status, created_at, updated_at) VALUES ($1, $2, 1, $3, 'active', 0, 0)`,
		old, FeatureExtraStorage, timeutil.Now()+3600*1000); err != nil {
		t.Fatal(err)
	}
	if c, err := d.OutboundClass(old); err != nil || c != OutboundPaid {
		t.Fatalf("OutboundClass(paid) = %q, %v", c, err)
	}
	_, _ = raw.Exec(`DELETE FROM subscriptions WHERE user_id = $1`, old)

	if full, err := d.FreeTierOverQuota(fresh); err != nil || full {
		t.Fatalf("FreeTierOverQuota(empty) = %v, %v", full, err)
	}

	for _, id := range []int64{fresh, old, admin, bouncy} {
		_, _ = raw.Exec(`DELETE FROM outbox_messages WHERE user_id = $1`, id)
		_, _ = raw.Exec(`DELETE FROM messages WHERE user_id = $1`, id)
		_, _ = raw.Exec(`DELETE FROM telegram_links WHERE user_id = $1`, id)
		_, _ = raw.Exec(`DELETE FROM folders WHERE user_id = $1`, id)
		_, _ = raw.Exec(`DELETE FROM users WHERE id = $1`, id)
	}
}

// Parallel sends must not all pass the check before any is counted.
func TestFreeTierParallelSends(t *testing.T) {
	d, raw, uid := billingEnv(t) // a service user past the warm-up week
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM outbox_messages WHERE user_id = $1`, uid) })
	var wg sync.WaitGroup
	var ok atomic.Int32
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if d.CreateOutboxMessage(&models.OutboxMessage{UserID: uid, From: "a@b.c", To: fmt.Sprintf("p%d@example.com", i), Subject: "s", Status: "pending"}) == nil {
				ok.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if n := ok.Load(); n != FreeRecipientsPerDay {
		t.Fatalf("%d parallel sends accepted, want %d", n, FreeRecipientsPerDay)
	}
}

func TestSendStoppedHoldsQueue(t *testing.T) {
	d, _, uid := billingEnv(t)
	if stopped, err := d.SendStopped(uid); err != nil || stopped {
		t.Fatalf("fresh: %v %v", stopped, err)
	}
	dead := map[string]string{}
	for i := 0; i < FreeBounceStop; i++ {
		dead[fmt.Sprintf("q%d@example.com", i)] = "rejected"
	}
	if err := d.RecordSendFailures(uid, dead); err != nil {
		t.Fatal(err)
	}
	if stopped, err := d.SendStopped(uid); err != nil || !stopped {
		t.Fatalf("after failures: %v %v", stopped, err)
	}
}

func TestAutostopTellsAdmins(t *testing.T) {
	d, raw, uid := billingEnv(t)
	admin := int64(424242000 + time.Now().UnixNano()%1000)
	if err := d.SetAdminTg([]int64{admin}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = d.SetAdminTg(nil)
		_, _ = raw.Exec(`DELETE FROM bot_notices WHERE tg_user_id = $1`, admin)
	})
	dead := map[string]string{}
	for i := 0; i < FreeBounceStop; i++ {
		dead[fmt.Sprintf("a%d@example.com", i)] = "mailbox_unavailable"
	}
	if err := d.RecordSendFailures(uid, dead); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		err := d.CreateOutboxMessage(&models.OutboxMessage{UserID: uid, From: "a@b.c", To: "x@example.com", Subject: "s", Status: "pending"})
		if !errors.Is(err, ErrSendStopped) {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM bot_notices WHERE tg_user_id = $1 AND kind = $2`,
		admin, fmt.Sprintf("admin:send_stopped:%d", uid)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("admin notices = %d, %v (want exactly one)", n, err)
	}
}

func TestComplaintsStopSending(t *testing.T) {
	d, raw, uid := billingEnv(t)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM outbox_messages WHERE user_id = $1`, uid) })
	for i := 0; i < FreeComplaintStop; i++ {
		mid := fmt.Sprintf("c%d.%d@lunlun.test", i, uid)
		if _, err := raw.Exec(`INSERT INTO outbox_messages (user_id, from_addr, to_addr, subject, body, status, retries, created_at, updated_at, message_id)
			VALUES ($1, 'a@b.c', 'x@y.z', 's', '', 'sent', 0, 0, 0, $2)`, uid, mid); err != nil {
			t.Fatal(err)
		}
		if stopped, _ := d.SendStopped(uid); stopped {
			t.Fatalf("stopped after %d complaints", i)
		}
		for j := 0; j < 2; j++ { // the same report twice counts once
			if found, err := d.ComplaintOnMessage("<" + mid + ">"); err != nil || !found {
				t.Fatalf("complaint %d: %v %v", i, found, err)
			}
		}
	}
	if stopped, err := d.SendStopped(uid); err != nil || !stopped {
		t.Fatalf("after %d complaints: %v %v", FreeComplaintStop, stopped, err)
	}
	if found, _ := d.ComplaintOnMessage("<not-ours@example.com>"); found {
		t.Fatal("a message not sent from here found")
	}
}
