package db

import (
	"fmt"
	"testing"
	"time"
)

func TestSpaceNoticesInAllChannels(t *testing.T) {
	d, raw, uid := billingEnv(t)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM user_notices WHERE user_id = $1`, uid) })
	var domID int64
	name := fmt.Sprintf("zznotice%d.test", time.Now().UnixNano())
	if err := raw.QueryRow(`INSERT INTO domains (domain, user_id, enabled, created_at, verified) VALUES ($1, $2, true, 0, true) RETURNING id`,
		name, uid).Scan(&domID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM domains WHERE id = $1`, domID) })
	if _, err := raw.Exec(`INSERT INTO mailboxes (user_id, domain_id, local_part, enabled, created_at) VALUES ($1, $2, 'me', true, 0)`, uid, domID); err != nil {
		t.Fatal(err)
	}
	// Files take 95% of the free gigabyte.
	d.SetFilesBytes(func(u int64) int64 {
		if u == uid {
			return FreeQuotaMB * 1024 * 1024 * 95 / 100
		}
		return 0
	})
	t.Cleanup(func() { d.SetFilesBytes(nil) })
	for i := 0; i < 2; i++ { // the second run within the week tells nothing new
		if _, err := d.CheckSpaceNotices(); err != nil {
			t.Fatal(err)
		}
	}
	ns, err := d.UnreadNotices(uid)
	if err != nil || len(ns) != 1 || ns[0].Kind != "space_90" {
		t.Fatalf("banner notices: %v %+v", err, ns)
	}
	var bot int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM bot_notices b JOIN telegram_links l ON l.tg_user_id = b.tg_user_id
		WHERE l.user_id = $1 AND b.kind = 'space_90'`, uid).Scan(&bot)
	if bot != 1 {
		t.Fatalf("bot notices = %d", bot)
	}
	mb, dom, err := d.NoticeMailbox(uid)
	if err != nil || mb.LocalPart != "me" || dom.ID != domID {
		t.Fatalf("notice mailbox: %v %+v", err, mb)
	}
	if err := d.DismissNotice(uid, ns[0].ID); err != nil {
		t.Fatal(err)
	}
	if ns, _ := d.UnreadNotices(uid); len(ns) != 0 {
		t.Fatal("dismissed notice still shown")
	}
}
