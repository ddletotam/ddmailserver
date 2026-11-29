package lists

import (
	"fmt"
	"net/textproto"
	"strings"
	"testing"
)

func TestBounceAddressRoundTrip(t *testing.T) {
	a := BounceAddress(42, "news+x@example.com", "tok")
	l, id, tag, ok := ParseBounceAddress(a)
	if !ok || id != 42 || l != "news+x@example.com" || tag != BounceTag(42, "tok") || tag == BounceTag(42, "other") {
		t.Fatalf("%s → %q %d %q %v", a, l, id, tag, ok)
	}
	if _, _, _, ok := ParseBounceAddress("news+b42@example.com"); ok {
		t.Fatal("address without a tag parsed")
	}
	if _, _, _, ok := ParseBounceAddress("news@example.com"); ok {
		t.Fatal("plain address parsed as VERP")
	}
}

func TestMessageIDRoundTrip(t *testing.T) {
	mid := MessageID(7, "news@example.com")
	if id, ok := DeliveryOfMessageID(mid); !ok || id != 7 {
		t.Fatalf("%s → %d %v", mid, id, ok)
	}
	if _, ok := DeliveryOfMessageID("<list.7.abc@example.com>"); ok {
		t.Fatal("short random part accepted")
	}
}

const dsn = "From: MAILER-DAEMON@mx.example.org\r\nTo: news+b9@example.com\r\nSubject: Undelivered\r\nMessage-ID: <x@y>\r\n" +
	"MIME-Version: 1.0\r\nContent-Type: multipart/report; report-type=delivery-status; boundary=\"B\"\r\n\r\n" +
	"--B\r\nContent-Type: text/plain\r\n\r\nNo such user\r\n" +
	"--B\r\nContent-Type: message/delivery-status\r\n\r\nReporting-MTA: dns; mx.example.org\r\n\r\n" +
	"Final-Recipient: rfc822; Gone@Example.org\r\nAction: failed\r\nStatus: 5.1.1\r\n\r\n" +
	"Final-Recipient: rfc822; later@example.org\r\nAction: delayed\r\nStatus: 4.4.1\r\n" +
	"--B--\r\n"

func TestFailedRecipients(t *testing.T) {
	got := FailedRecipients([]byte(dsn))
	if len(got) != 1 || got[0] != "gone@example.org" {
		t.Fatalf("%v", got)
	}
	if FailedRecipients([]byte("Subject: hi\r\n\r\nbody")) != nil {
		t.Fatal("plain letter read as DSN")
	}
}

func TestComplaintMessageID(t *testing.T) {
	arf := "From: fbl@corp.mail.ru\r\nTo: fbl@lunlun.email\r\nSubject: complaint\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/report; report-type=feedback-report; boundary=\"F\"\r\n\r\n" +
		"--F\r\nContent-Type: text/plain\r\n\r\nspam complaint\r\n" +
		"--F\r\nContent-Type: message/feedback-report\r\n\r\nFeedback-Type: abuse\r\nVersion: 1\r\n\r\n" +
		"--F\r\nContent-Type: text/rfc822-headers\r\n\r\nFrom: news@example.com\r\nMessage-ID: <list.5.aaaaaaaaaaaaaaaaaaaaaaaa@example.com>\r\nSubject: x\r\n" +
		"--F--\r\n"
	if got := ComplaintMessageID([]byte(arf)); got != "<list.5.aaaaaaaaaaaaaaaaaaaaaaaa@example.com>" {
		t.Fatalf("%q", got)
	}
	if ComplaintMessageID([]byte(dsn)) != "" || !strings.Contains(dsn, "delivery-status") {
		t.Fatal("DSN read as complaint")
	}
}

func TestFailKindSeparatesSpamFromGone(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&textproto.Error{Code: 550, Msg: "5.1.1 No such user"}, "gone"},
		{fmt.Errorf("RCPT TO <x@y> failed: %w", &textproto.Error{Code: 550, Msg: "No such user here"}), "gone"},
		{fmt.Errorf("RCPT TO <x@y> failed: %w", &textproto.Error{Code: 550, Msg: "Message rejected as spam"}), "refused"},
		{fmt.Errorf("RCPT TO <x@y> failed: %w", &textproto.Error{Code: 550, Msg: "5.7.1 Blocked by policy"}), "refused"},
		{&textproto.Error{Code: 550, Msg: "spam message rejected"}, "refused"},
		{&textproto.Error{Code: 552, Msg: "5.2.2 Mailbox full"}, "refused"},
	}
	for _, c := range cases {
		if got := failKind(c.err); got != c.want {
			t.Errorf("%v → %q, want %q", c.err, got, c.want)
		}
	}
}
