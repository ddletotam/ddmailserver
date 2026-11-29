package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

func TestInactiveSpaceFreed(t *testing.T) {
	d, raw, uid := billingEnv(t)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM user_notices WHERE user_id = $1`, uid) })
	folder, err := d.GetOrCreateLocalFolder(uid, "INBOX", "inbox")
	if err != nil {
		t.Fatal(err)
	}
	var msgID int64
	if err := raw.QueryRow(`INSERT INTO messages (user_id, folder_id, message_id, from_addr, uid, subject, body, body_html, raw_email, attachments, size, created_at)
		VALUES ($1, $2, $3, 'a@b.c', 1, 'x', 'Привет', '<p>Привет</p>', $4, 1, 100000, 0) RETURNING id`,
		uid, folder.ID, fmt.Sprintf("<i%d@test>", uid), make([]byte, 50000)).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO attachments (message_id, filename, content_type, size, data, created_at) VALUES ($1, 'a.bin', 'application/octet-stream', 40000, $2, 0)`,
		msgID, make([]byte, 40000)); err != nil {
		t.Fatal(err)
	}
	setIdle := func(d time.Duration) {
		if _, err := raw.Exec(`UPDATE users SET last_active_at = $2 WHERE id = $1`, uid, timeutil.Now()-d.Milliseconds()); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	setIdle(340 * day) // 11+ months: a warning only
	if _, err := d.SweepInactive(); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM attachments WHERE message_id = $1`, msgID).Scan(&n)
	ns, _ := d.UnreadNotices(uid)
	if n != 1 || len(ns) != 1 || ns[0].Kind != "inactive_month" {
		t.Fatalf("after 340 days: attachments %d, notices %+v", n, ns)
	}
	setIdle(370 * day)
	if _, err := d.SweepInactive(); err != nil {
		t.Fatal(err)
	}
	var body string
	var rawLen, size int64
	_ = raw.QueryRow(`SELECT COALESCE(body, ''), COALESCE(octet_length(raw_email), 0), size FROM messages WHERE id = $1`, msgID).Scan(&body, &rawLen, &size)
	_ = raw.QueryRow(`SELECT COUNT(*) FROM attachments WHERE message_id = $1`, msgID).Scan(&n)
	if n != 0 || rawLen != 0 || body != "Привет" || size > 1000 {
		t.Fatalf("after a year: attachments %d, raw %d, body %q, size %d", n, rawLen, body, size)
	}
	var freedNotices int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM user_notices WHERE user_id = $1 AND kind = 'space_freed'`, uid).Scan(&freedNotices)
	if freedNotices != 1 {
		t.Fatalf("space_freed notices = %d", freedNotices)
	}
	// Freed once per idle spell; signing in starts a new one.
	if freed, _ := d.SweepInactive(); freed != 0 {
		t.Fatal("freed twice")
	}
}
