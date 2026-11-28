package mx

import (
	"strings"
	"testing"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/lists"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/emersion/go-smtp"
)

// listDir: no mailboxes at all, one list letter (delivery 9) out.
type listDir struct{ bounced, complained int }

func (listDir) GetDomainByName(string) (*models.Domain, error) {
	return &models.Domain{ID: 1, Domain: "example.com", Enabled: true, Verified: true}, nil
}
func (listDir) GetMailbox(int64, string) (*models.Mailbox, error) { return nil, db.ErrMailboxNotFound }
func (listDir) ListDeliveryForReport(id int64) (*db.ListReportTarget, error) {
	if id != 9 {
		return nil, db.ErrListNotFound
	}
	return &db.ListReportTarget{DeliveryID: 9, ListAddr: "news@example.com", Email: "gone@example.org", Token: "tok",
		MessageID: "<list.9.aaaaaaaaaaaaaaaaaaaaaaaa@example.com>"}, nil
}
func (d *listDir) ListLateBounce(*db.ListReportTarget) error      { d.bounced++; return nil }
func (d *listDir) ListComplaint(*db.ListReportTarget, bool) error { d.complained++; return nil }

func TestListBounceToVERPConsumed(t *testing.T) {
	dir := &listDir{}
	s := &Session{directory: dir}
	if err := s.Mail("", &smtp.MailOptions{}); err != nil { // "<>" — a bounce
		t.Fatal(err)
	}
	if err := s.Rcpt(lists.BounceAddress(9, "news@example.com", "tok"), &smtp.RcptOptions{}); err != nil {
		t.Fatalf("VERP address refused: %v", err)
	}
	if err := s.Rcpt("news+b9-"+lists.BounceTag(9, "guess")+"@example.com", &smtp.RcptOptions{}); err == nil {
		t.Fatal("forged tag accepted")
	}
	if err := s.Rcpt(lists.BounceAddress(10, "news@example.com", "tok"), &smtp.RcptOptions{}); err == nil {
		t.Fatal("unknown delivery accepted")
	}
	if err := s.Rcpt(lists.BounceAddress(9, "other@example.com", "tok"), &smtp.RcptOptions{}); err == nil {
		t.Fatal("delivery of another list accepted")
	}
	dsn := "From: MAILER-DAEMON@mx.example.org\r\nTo: news+b9@example.com\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/report; report-type=delivery-status; boundary=\"B\"\r\n\r\n" +
		"--B\r\nContent-Type: message/delivery-status\r\n\r\nReporting-MTA: dns; mx.example.org\r\n\r\n" +
		"Final-Recipient: rfc822; gone@example.org\r\nAction: failed\r\nStatus: 5.1.1\r\n--B--\r\n"
	if err := s.Data(strings.NewReader(dsn)); err != nil {
		t.Fatalf("bounce refused: %v", err)
	}
	if dir.bounced != 1 {
		t.Fatalf("bounced = %d", dir.bounced)
	}
}
