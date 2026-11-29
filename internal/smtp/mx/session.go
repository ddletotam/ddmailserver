package mx

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/mail"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/lists"
	"github.com/ddletotam/ddmailserver/internal/parser"
	"github.com/ddletotam/ddmailserver/internal/smtp/localdelivery"
	"github.com/emersion/go-smtp"
)

// Recipient holds info about a validated recipient
type Recipient = localdelivery.Recipient

// Session represents an MX SMTP session
type Session struct {
	directory  localdelivery.Directory
	deliverer  *localdelivery.Deliverer
	from       string
	fromDomain string
	senderIP   string
	recipients []*Recipient
	conn       *smtp.Conn // HELO name and TLS state for the Received header
	// mailSeen: MAIL FROM was given — "<>" (a bounce) leaves from empty.
	mailSeen bool
	// listReports: deliveries of mailing-list letters this message (a
	// bounce to a VERP address) reports on; it is not stored anywhere.
	listReports []int64
}

// listReporter is what reports on mailing-list letters need (db.DB).
type listReporter interface {
	ListDeliveryForReport(id int64) (*db.ListReportTarget, error)
	ListLateBounce(t *db.ListReportTarget) error
	ListComplaint(t *db.ListReportTarget, fromFBL bool) error
}

// complaintRecorder records feedback-loop complaints on ordinary mail (db.DB).
type complaintRecorder interface {
	ComplaintOnMessage(mid string) (bool, error)
}

// fblDomains send feedback-loop complaints (ARF) of mail services. Their
// reports, with SPF passing for the envelope sender, are trusted to stop a
// list; anyone else's only unsubscribe the recipient.
var fblDomains = []string{"mail.ru", "corp.mail.ru", "yandex.ru", "yandex.net", "yahoo.com", "yahoo.net", "outlook.com", "hotmail.com"}

func (s *Session) fromFBL() bool {
	d := strings.ToLower(s.fromDomain)
	known := false
	for _, f := range fblDomains {
		if d == f || strings.HasSuffix(d, "."+f) {
			known = true
			break
		}
	}
	if !known || s.senderIP == "" {
		return false
	}
	res, _ := parser.NewSPFChecker().CheckSPF(s.senderIP, d)
	return res == parser.AuthResultPass
}

// listBounceTarget: email is the VERP address of a list letter
// (list+b<id>@domain) of a list hosted here.
func (s *Session) listBounceTarget(email string) (int64, bool) {
	lr, ok := s.directory.(listReporter)
	if !ok {
		return 0, false
	}
	listAddr, id, tag, ok := lists.ParseBounceAddress(email)
	if !ok {
		return 0, false
	}
	t, err := lr.ListDeliveryForReport(id)
	if err != nil || !strings.EqualFold(t.ListAddr, listAddr) ||
		!hmac.Equal([]byte(tag), []byte(lists.BounceTag(id, t.Token))) {
		return 0, false
	}
	return id, true
}

// handleListBounce records the failed subscribers a bounce reports.
func (s *Session) handleListBounce(raw []byte) {
	lr := s.directory.(listReporter)
	failed := lists.FailedRecipients(raw)
	for _, id := range s.listReports {
		t, err := lr.ListDeliveryForReport(id)
		if err != nil {
			continue
		}
		for _, f := range failed {
			if strings.EqualFold(f, t.Email) {
				if err := lr.ListLateBounce(t); err != nil {
					log.Printf("MX: list bounce of delivery %d: %v", id, err)
				} else {
					log.Printf("MX: list %s: late bounce for delivery %d", t.ListAddr, id)
				}
				break
			}
		}
	}
}

// handleListComplaint: an ARF complaint about a list letter unsubscribes its
// recipient; about an ordinary message sent from here (feedback loops only)
// it counts toward its sender's autostop. The full Message-ID must match the one sent — its random part
// is known only to the recipient, so a complaint can't be forged blindly.
func (s *Session) handleListComplaint(raw []byte) {
	lr, ok := s.directory.(listReporter)
	if !ok {
		return
	}
	mid := lists.ComplaintMessageID(raw)
	id, ok := lists.DeliveryOfMessageID(mid)
	if !ok {
		// An ordinary message of one of our users. Only a feedback loop's
		// report counts: anyone else's could stop someone's sending.
		if cr, isCR := s.directory.(complaintRecorder); isCR && mid != "" && s.fromFBL() {
			if found, err := cr.ComplaintOnMessage(mid); err != nil {
				log.Printf("MX: complaint on %s: %v", mid, err)
			} else if found {
				log.Printf("MX: feedback-loop complaint on a message sent from here")
			}
		}
		return
	}
	t, err := lr.ListDeliveryForReport(id)
	if err != nil || t.MessageID == "" || t.MessageID != mid {
		return
	}
	if err := lr.ListComplaint(t, s.fromFBL()); err != nil {
		log.Printf("MX: list complaint on delivery %d: %v", id, err)
		return
	}
	log.Printf("MX: list %s: complaint on delivery %d", t.ListAddr, id)
}

// AuthPlain - MX server does not require authentication
func (s *Session) AuthPlain(username, password string) error {
	// MX server accepts mail from anyone, no auth needed
	return nil
}

// Mail is called to set the sender (MAIL FROM)
func (s *Session) Mail(from string, opts *smtp.MailOptions) error {
	log.Printf("MX: MAIL FROM: %s", from)
	s.from = from
	s.mailSeen = true

	// Extract domain for SPF check
	email := s.extractEmail(from)
	_, domain := s.splitEmail(email)
	s.fromDomain = domain

	return nil
}

// Rcpt is called to set a recipient (RCPT TO)
// This is where we validate if we accept mail for this address
func (s *Session) Rcpt(to string, opts *smtp.RcptOptions) error {
	log.Printf("MX: RCPT TO: %s", to)

	email := s.extractEmail(to)
	rcpt, err := localdelivery.Lookup(s.directory, email)
	if err != nil {
		// A bounce of a mailing-list letter, to its VERP address.
		if id, ok := s.listBounceTarget(email); ok {
			s.listReports = append(s.listReports, id)
			return nil
		}
		return rcptError(email, err)
	}

	// Mailbox quota (off unless the administrator set one): a full mailbox
	// with its own account refuses new mail like any server does.
	if q, ok := s.directory.(interface{ MailboxOverQuota(int64) (bool, error) }); ok && rcpt.Mailbox != nil {
		if full, err := q.MailboxOverQuota(rcpt.Mailbox.PrincipalID); err == nil && full {
			return &smtp.SMTPError{Code: 552, EnhancedCode: smtp.EnhancedCode{5, 2, 2}, Message: "Mailbox full"}
		}
	}
	// Free tier of the sign-up service: 1 GB (docs/lunlun-bot-plan.md).
	if q, ok := s.directory.(interface{ FreeTierOverQuota(int64) (bool, error) }); ok && rcpt.Mailbox != nil {
		if full, err := q.FreeTierOverQuota(rcpt.Mailbox.StoreUserID()); err == nil && full {
			return &smtp.SMTPError{Code: 552, EnhancedCode: smtp.EnhancedCode{5, 2, 2}, Message: "Mailbox full"}
		}
	}
	s.recipients = append(s.recipients, rcpt)
	log.Printf("MX: Accepted recipient %s (user_id=%d)", rcpt.Email, rcpt.Mailbox.StoreUserID())
	return nil
}

// rcptError turns a lookup failure into the RCPT reply. It must be an
// *smtp.SMTPError: go-smtp answers any other error with 451, so the plain
// errors.New("550 No such user here") this used to return went out as
// "451 4.0.0 550 No such user here" — a temporary failure, and the sending
// MTA retried mail for a non-existent mailbox for days instead of bouncing it.
func rcptError(email string, err error) error {
	var reject *localdelivery.RejectError
	switch {
	case errors.Is(err, localdelivery.ErrNotLocal):
		log.Printf("MX: Domain of %s not handled", email)
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Relay access denied - domain not handled"}
	case errors.As(err, &reject):
		log.Printf("MX: Rejecting recipient %s: %s", email, reject.Message)
		return &smtp.SMTPError{
			Code:         reject.Code,
			EnhancedCode: smtp.EnhancedCode{reject.Enhanced[0], reject.Enhanced[1], reject.Enhanced[2]},
			Message:      reject.Message,
		}
	default:
		log.Printf("MX: Recipient lookup for %s failed: %v", email, err)
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary failure looking up recipient, try again later"}
	}
}

// Data is called when the client sends the message body
func (s *Session) Data(r io.Reader) error {
	log.Printf("MX: Receiving message from %s to %d recipients", s.from, len(s.recipients))

	// An empty reverse-path ("<>") is a bounce and is legitimate; only a
	// missing MAIL command is an error.
	if !s.mailSeen {
		return errors.New("503 No sender specified")
	}

	if len(s.recipients) == 0 && len(s.listReports) == 0 {
		return errors.New("503 No valid recipients")
	}

	// Read the entire message
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		return fmt.Errorf("failed to read message: %w", err)
	}

	// Reports on mailing-list letters: a bounce to the VERP address is
	// consumed here; a complaint (ARF) is acted on and still delivered to
	// the mailbox it was sent to.
	if len(s.listReports) > 0 {
		s.handleListBounce(buf.Bytes())
		if len(s.recipients) == 0 {
			return nil
		}
	}
	s.handleListComplaint(buf.Bytes())

	// Our own trace header (RFC 5321 §4.4): who handed the message over, and
	// whether over TLS. Without it the stored message had no record of this
	// hop, and the spam check scored every direct delivery "only one Received
	// hop". Prepended, so DKIM signatures stay valid.
	messageData := append([]byte(s.receivedHeader(time.Now())), buf.Bytes()...)

	// Parse the message using the new parser
	p := parser.New()
	parsed, err := p.ParseBytes(messageData)
	if err != nil {
		log.Printf("MX: Failed to parse message: %v", err)
		// Still try to save with minimal info
		parsed = &parser.ParsedMessage{
			RawData: messageData,
			RawSize: int64(len(messageData)),
		}
	}

	// Every message's identity is (user_id, Message-ID). We never invent one
	// server-side — a message without a client-assigned Message-ID is rejected
	// with a hard 5xx so the sender sees an explicit error.
	if parsed.MessageID == "" {
		log.Printf("MX: REJECT message from %s — no Message-ID header", s.from)
		return errors.New("550 Message rejected: missing Message-ID header")
	}

	fromAddr := parser.FormatAddress(parsed.From)
	if fromAddr == "" {
		fromAddr = s.from
	}

	// Reject messages with empty To header or where no To address matches our mailboxes
	if len(parsed.To) == 0 {
		log.Printf("MX: Rejecting message from %s - empty To header", fromAddr)
		return errors.New("550 Message rejected - no recipients in To header")
	}
	if !s.hasLocalRecipientInHeaders(parsed.To, parsed.Cc) {
		log.Printf("MX: Rejecting message from %s - no valid local address in To/Cc headers (To: %s)", fromAddr, parser.FormatAddressList(parsed.To))
		return errors.New("550 Message rejected - recipient not in To/Cc headers")
	}

	// Log if we found embedded messages or attachments
	if len(parsed.EmbeddedMessages) > 0 {
		log.Printf("MX: Message contains %d embedded message(s)", len(parsed.EmbeddedMessages))
	}
	if len(parsed.Attachments) > 0 {
		log.Printf("MX: Message contains %d attachment(s)", len(parsed.Attachments))
		for _, att := range parsed.Attachments {
			if att.IsDangerous {
				log.Printf("MX: WARNING - Dangerous attachment detected: %s (%s)", att.Filename, att.ContentType)
			}
		}
	}

	env := localdelivery.Envelope{From: s.from, FromDomain: s.fromDomain, SenderIP: s.senderIP}
	results, errs := s.deliverer.Deliver(env, messageData, parsed, s.recipients)

	// A duplicate is a recipient that already has this message: accepting it
	// again is correct (answering 451 would make the sender retry forever).
	accepted := 0
	for i, res := range results {
		if res == localdelivery.Failed {
			log.Printf("MX: Failed to deliver to %s: %v", s.recipients[i].Email, errs[i])
			continue
		}
		accepted++
	}

	if accepted == 0 {
		return errors.New("451 Failed to deliver message to any recipient")
	}

	log.Printf("MX: Message delivered to %d/%d recipients", accepted, len(s.recipients))
	return nil
}

// receivedHeader is "Received: from <helo> ([ip]) by <host> with ESMTP[S] ...".
func (s *Session) receivedHeader(now time.Time) string {
	helo, by := "unknown", "localhost"
	var tlsState *tls.ConnectionState
	if s.conn != nil {
		if h := s.conn.Hostname(); h != "" {
			helo = h
		}
		if srv := s.conn.Server(); srv != nil && srv.Domain != "" {
			by = srv.Domain
		}
		if st, ok := s.conn.TLSConnectionState(); ok {
			tlsState = &st
		}
	}
	var forAddr string
	if len(s.recipients) == 1 {
		forAddr = s.recipients[0].Email
	}
	return formatReceived(helo, reverseName(s.senderIP), s.senderIP, by, tlsState, forAddr, now)
}

// reverseName is the PTR name of ip, "unknown" without one — as Postfix
// writes it; the spam check reads it from the origin hop.
func reverseName(ip string) string {
	if ip == "" {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	names, err := net.DefaultResolver.LookupAddr(ctx, ip)
	if err != nil || len(names) == 0 {
		return "unknown"
	}
	return strings.TrimSuffix(names[0], ".")
}

func formatReceived(helo, ptr, ip, by string, st *tls.ConnectionState, forAddr string, now time.Time) string {
	var b strings.Builder
	b.WriteString("Received: from ")
	b.WriteString(sanitizeTrace(helo))
	if ip != "" {
		b.WriteString(" (" + sanitizeTrace(ptr) + " [" + ip + "])")
	}
	b.WriteString("\r\n\tby " + by + " with ")
	if st != nil {
		b.WriteString("ESMTPS (" + tls.VersionName(st.Version) + " " + tls.CipherSuiteName(st.CipherSuite) + ")")
	} else {
		b.WriteString("ESMTP")
	}
	if forAddr != "" {
		b.WriteString("\r\n\tfor <" + sanitizeTrace(forAddr) + ">")
	}
	b.WriteString("; " + now.Format(time.RFC1123Z) + "\r\n")
	return b.String()
}

// sanitizeTrace keeps a client-supplied token from breaking the header:
// no line breaks, spaces, angle brackets or parentheses.
func sanitizeTrace(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x21 || r == 0x7f || strings.ContainsRune("<>()[];", r) {
			return -1
		}
		return r
	}, v)
}

// Reset resets the session state
func (s *Session) Reset() {
	log.Printf("MX: Session reset")
	s.from = ""
	s.mailSeen = false
	s.recipients = nil
	s.listReports = nil
}

// Logout is called when the client logs out
func (s *Session) Logout() error {
	log.Printf("MX: Session logout")
	return nil
}

// extractEmail extracts email address from various formats
func (s *Session) extractEmail(addr string) string {
	addr = strings.TrimSpace(addr)

	// Handle formats like:
	// - "user@example.com"
	// - "Name <user@example.com>"
	// - "<user@example.com>"

	start := strings.Index(addr, "<")
	end := strings.Index(addr, ">")

	if start >= 0 && end > start {
		return strings.TrimSpace(addr[start+1 : end])
	}

	return strings.ToLower(addr)
}

// splitEmail splits email into local part and domain
func (s *Session) splitEmail(email string) (string, string) {
	parts := strings.SplitN(strings.ToLower(email), "@", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// hasLocalRecipientInHeaders checks if any envelope recipient appears in the To or Cc headers
func (s *Session) hasLocalRecipientInHeaders(to []*mail.Address, cc []*mail.Address) bool {
	headerAddrs := make(map[string]bool)
	for _, addr := range to {
		if addr != nil {
			headerAddrs[strings.ToLower(addr.Address)] = true
		}
	}
	for _, addr := range cc {
		if addr != nil {
			headerAddrs[strings.ToLower(addr.Address)] = true
		}
	}
	for _, rcpt := range s.recipients {
		if headerAddrs[strings.ToLower(rcpt.Email)] {
			return true
		}
	}
	return false
}
