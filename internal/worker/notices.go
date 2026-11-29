package worker

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"mime"
	"net/mail"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/outbox"
	"github.com/ddletotam/ddmailserver/internal/parser"
	"github.com/ddletotam/ddmailserver/internal/smtp/localdelivery"
)

// Service notices by mail (owner, 2026-11-29): every notice (db.notifyUserOnce)
// also comes as a letter into the user's own mailbox — besides the bot and
// the cabinet banner. Delivered straight into the mailbox, past the space
// check: «место закончилось» must arrive exactly when the space is full.

// EnableNoticeMail turns notice letters on; they come from noreply@domain.
func (s *Scheduler) EnableNoticeMail(domain string) { s.noticeDomain.Store(&domain) }

// noticeSubject: the subject of a notice letter by its kind.
func noticeSubject(kind string) string {
	switch {
	case strings.HasPrefix(kind, "space_full"):
		return "Место закончилось — новые письма не принимаются"
	case strings.HasPrefix(kind, "space_90"):
		return "Место почти закончилось"
	case kind == "send_stopped":
		return "Отправка писем остановлена на сутки"
	case kind == "outgoing_spam":
		return "Письмо не отправлено: похоже на спам"
	case kind == "low_balance":
		return "Не хватает звёзд для продления"
	case kind == "suspended":
		return "Платные возможности отключены"
	case strings.HasPrefix(kind, "list_"):
		return "Рассылка остановлена"
	}
	return "Служебное уведомление"
}

func (s *Scheduler) runNoticeMail() {
	dp := s.noticeDomain.Load()
	if dp == nil || s.localDelivery == nil {
		return
	}
	domain := *dp
	ns, err := s.database.UnmailedNotices(20)
	if err != nil {
		log.Printf("Notice mail: %v", err)
		return
	}
	for _, n := range ns {
		if err := s.mailNotice(domain, n); err != nil {
			log.Printf("Notice mail %d to user %d: %v", n.ID, n.UserID, err)
			continue // retried next tick
		}
		if err := s.database.MarkNoticeMailed(n.ID); err != nil {
			log.Printf("Notice mail %d: %v", n.ID, err)
		}
	}
}

func (s *Scheduler) mailNotice(domain string, n db.UserNotice) error {
	mb, d, err := s.database.NoticeMailbox(n.UserID)
	if err != nil {
		return nil // no mailbox of its own: the bot and the banner carry it
	}
	to := mb.LocalPart + "@" + d.Domain
	raw := composeNotice(domain, to, n, time.Now())
	parsed, err := parser.New().ParseBytes(raw)
	if err != nil {
		return err
	}
	rcpt := &localdelivery.Recipient{Email: to, LocalPart: mb.LocalPart, Mailbox: mb, Domain: d}
	res, errs := s.localDelivery.Deliver(localdelivery.Envelope{From: "noreply@" + domain, FromDomain: domain, Trusted: true},
		raw, parsed, []*localdelivery.Recipient{rcpt})
	if len(res) == 1 && res[0] == localdelivery.Failed {
		return errs[0]
	}
	return nil
}

func composeNotice(domain, to string, n db.UserNotice, now time.Time) []byte {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	var w strings.Builder
	from := mail.Address{Name: domain, Address: "noreply@" + domain}
	fmt.Fprintf(&w, "From: %s\r\n", from.String())
	fmt.Fprintf(&w, "To: <%s>\r\n", to)
	fmt.Fprintf(&w, "Subject: %s\r\n", mime.BEncoding.Encode("utf-8", noticeSubject(n.Kind)))
	fmt.Fprintf(&w, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&w, "Message-ID: <notice.%d.%s@%s>\r\n", n.ID, hex.EncodeToString(b), domain)
	w.WriteString("MIME-Version: 1.0\r\nAuto-Submitted: auto-generated\r\n")
	outbox.WriteTextPart(&w, "text/plain", n.Text+"\n\n—\nСлужебное уведомление "+domain+
		". То же сообщение — в Telegram-боте и в кабинете https://mail."+domain+".\n")
	return []byte(w.String())
}

// runSpaceWatch warns users whose space is nearly or wholly taken, hourly.
func (s *Scheduler) runSpaceWatch() {
	if time.Since(s.spaceLastRun) < time.Hour {
		return
	}
	s.spaceLastRun = time.Now()
	go func() {
		if n, err := s.database.CheckSpaceNotices(); err != nil {
			log.Printf("Space watch: %v", err)
		} else if n > 0 {
			log.Printf("Space watch: %d user(s) told", n)
		}
	}()
}

// runInactiveSweep warns inactive users and frees their space, daily.
func (s *Scheduler) runInactiveSweep() {
	if time.Since(s.inactiveLastRun) < 24*time.Hour {
		return
	}
	s.inactiveLastRun = time.Now()
	go func() {
		if n, err := s.database.SweepInactive(); err != nil {
			log.Printf("Inactive sweep: %v", err)
		} else if n > 0 {
			log.Printf("Inactive sweep: space of %d user(s) freed", n)
		}
	}()
}
