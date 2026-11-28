package lists

import (
	"bufio"
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
)

// Reports that come back by mail after a list letter was accepted: a bounce
// (DSN, RFC 3464) to the VERP address, and a complaint (ARF, RFC 5965) that a
// mail service's feedback loop sends when a recipient presses «это спам».

var bounceLocalRe = regexp.MustCompile(`^(.+)\+b(\d+)-([0-9a-f]{12})$`)

// ParseBounceAddress splits a VERP address into the list address, the
// delivery id and its tag (check it with BounceTag).
func ParseBounceAddress(addr string) (listAddr string, deliveryID int64, tag string, ok bool) {
	local, domain, found := strings.Cut(strings.ToLower(strings.TrimSpace(addr)), "@")
	if !found {
		return "", 0, "", false
	}
	m := bounceLocalRe.FindStringSubmatch(local)
	if m == nil {
		return "", 0, "", false
	}
	id, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return "", 0, "", false
	}
	return m[1] + "@" + domain, id, m[3], true
}

// report returns the parts of a multipart/report of reportType.
func report(raw []byte, reportType string) ([]*multipart.Part, [][]byte) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/report" || !strings.EqualFold(params["report-type"], reportType) || params["boundary"] == "" {
		return nil, nil
	}
	r := multipart.NewReader(m.Body, params["boundary"])
	var parts []*multipart.Part
	var bodies [][]byte
	for {
		p, err := r.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(io.LimitReader(p, 1<<20))
		parts = append(parts, p)
		bodies = append(bodies, b)
	}
	return parts, bodies
}

// FailedRecipients returns the recipients a DSN reports as failed for good
// (Action: failed, Status 5.x.x), lower-cased.
func FailedRecipients(raw []byte) []string {
	parts, bodies := report(raw, "delivery-status")
	var out []string
	for i, p := range parts {
		mt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if mt != "message/delivery-status" {
			continue
		}
		// Per-message fields, then a block per recipient, separated by blank lines.
		r := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(bodies[i], '\r', '\n'))))
		for {
			h, err := r.ReadMIMEHeader()
			if len(h) > 0 && strings.EqualFold(strings.TrimSpace(h.Get("Action")), "failed") &&
				strings.HasPrefix(strings.TrimSpace(h.Get("Status")), "5") {
				rcpt := h.Get("Final-Recipient")
				if rcpt == "" {
					rcpt = h.Get("Original-Recipient")
				}
				if _, addr, ok := strings.Cut(rcpt, ";"); ok {
					out = append(out, strings.ToLower(strings.Trim(strings.TrimSpace(addr), "<>")))
				}
			}
			if err != nil {
				break
			}
		}
	}
	return out
}

// ComplaintMessageID returns the Message-ID of the letter an ARF complaint is
// about; "" — not a complaint.
func ComplaintMessageID(raw []byte) string {
	parts, bodies := report(raw, "feedback-report")
	for i, p := range parts {
		mt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if mt != "message/rfc822" && mt != "text/rfc822-headers" {
			continue
		}
		body := bodies[i]
		if !bytes.Contains(body, []byte("\r\n\r\n")) && !bytes.Contains(body, []byte("\n\n")) {
			body = append(body, '\r', '\n', '\r', '\n') // headers only
		}
		if m, err := mail.ReadMessage(bytes.NewReader(body)); err == nil {
			return strings.TrimSpace(m.Header.Get("Message-ID"))
		}
	}
	return ""
}
