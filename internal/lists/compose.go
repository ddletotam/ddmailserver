// Package lists sends mailing-list letters (docs/lunlun-bot-plan.md,
// «Рассылки»): a personal copy of the owner's letter to every subscriber,
// with a one-click unsubscribe, and the confirmation requests.
package lists

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/outbox"
)

// Letter is what one delivery needs to be put together.
type Letter struct {
	ListAddr  string
	ListTitle string
	To        string
	Token     string // the subscriber's link token
	BaseURL   string // https://mail.lunlun.email
	BotName   string // robotohobot
	Now       time.Time
	MessageID string // "" — a random one
}

func (l Letter) unsubscribeURL() string { return l.BaseURL + "/l/u/" + l.Token }
func (l Letter) confirmURL() string     { return l.BaseURL + "/l/c/" + l.Token }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MessageID is the Message-ID of a list letter: the delivery id ties a
// later complaint to it, the random part makes it unguessable.
func MessageID(deliveryID int64, listAddr string) string {
	_, domain, _ := strings.Cut(listAddr, "@")
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return fmt.Sprintf("<list.%d.%s@%s>", deliveryID, hex.EncodeToString(b), domain)
}

var listMessageIDRe = regexp.MustCompile(`^<list\.(\d+)\.[0-9a-f]{24}@[^>]+>$`)

// DeliveryOfMessageID is the delivery a list letter's Message-ID names.
func DeliveryOfMessageID(mid string) (int64, bool) {
	m := listMessageIDRe.FindStringSubmatch(strings.TrimSpace(mid))
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	return id, err == nil
}

// BounceAddress is the envelope sender of a list letter (VERP): a bounce
// coming back to it names the delivery. The tag is an HMAC keyed by the
// subscriber's link token, so a bounce can't be forged for a delivery id
// guessed from the sequence (review 2026-11-28).
func BounceAddress(deliveryID int64, listAddr, token string) string {
	local, domain, _ := strings.Cut(listAddr, "@")
	return fmt.Sprintf("%s+b%d-%s@%s", local, deliveryID, BounceTag(deliveryID, token), domain)
}

// BounceTag is the HMAC part of a VERP address.
func BounceTag(deliveryID int64, token string) string {
	m := hmac.New(sha256.New, []byte(token))
	fmt.Fprintf(m, "list-bounce:%d", deliveryID)
	return hex.EncodeToString(m.Sum(nil))[:12]
}

func (l Letter) commonHeaders(w *strings.Builder, subject, fromName string) {
	from := mail.Address{Name: fromName, Address: l.ListAddr}
	fmt.Fprintf(w, "From: %s\r\n", from.String())
	fmt.Fprintf(w, "To: <%s>\r\n", l.To)
	fmt.Fprintf(w, "Subject: %s\r\n", subject)
	fmt.Fprintf(w, "Date: %s\r\n", l.Now.Format(time.RFC1123Z))
	mid := l.MessageID
	if mid == "" {
		mid = MessageID(0, l.ListAddr)
	}
	fmt.Fprintf(w, "Message-ID: %s\r\n", mid)
	w.WriteString("MIME-Version: 1.0\r\n")
}

// service is the name of the service, from BaseURL: https://mail.lunlun.email → lunlun.email.
func (l Letter) service() string {
	h := strings.TrimPrefix(strings.TrimPrefix(l.BaseURL, "https://"), "http://")
	h, _, _ = strings.Cut(h, "/")
	return strings.TrimPrefix(h, "mail.")
}

// Confirmation is the letter asking to confirm a subscription. It must not
// look like phishing — a terse «confirm» with a lone link from an unknown
// name is what Mail.ru took for spam (2026-11-28): it says who sends it and
// why, how the request was made, what happens without a click, and comes as
// text and HTML.
func Confirmation(l Letter) []byte {
	svc := l.service()
	var w strings.Builder
	l.commonHeaders(&w, mime.BEncoding.Encode("utf-8", "Подтвердите подписку на «"+l.ListTitle+"»"),
		"«"+l.ListTitle+"» через "+svc)
	w.WriteString("Auto-Submitted: auto-generated\r\n")
	boundary := "lunlun-confirm-" + randomHex(8)
	fmt.Fprintf(&w, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", boundary)

	when := l.Now.In(time.FixedZone("MSK", 3*3600)).Format("02.01.2006 в 15:04 (МСК)")
	fmt.Fprintf(&w, "--%s\r\n", boundary)
	outbox.WriteTextPart(&w, "text/plain", fmt.Sprintf(
		"Здравствуйте!\n\n"+
			"%s через Telegram-бота @%s попросили присылать на адрес %s рассылку «%s» (её адрес — %s). "+
			"Рассылки на %s работают только с согласия получателя, поэтому сначала мы спрашиваем вас.\n\n"+
			"Чтобы подписаться, откройте ссылку и нажмите «Подтвердить подписку»:\n%s\n\n"+
			"Если вы не подписывались — просто ничего не делайте. Без подтверждения адрес в рассылку не попадёт "+
			"и других писем от неё не будет; через 48 часов запрос удалится сам.\n\n"+
			"—\n%s — почта и рассылки. Это письмо отправлено автоматически, отвечать на него не нужно.\n",
		when, l.BotName, l.To, l.ListTitle, l.ListAddr, svc, l.confirmURL(), svc))

	e := html.EscapeString
	fmt.Fprintf(&w, "--%s\r\n", boundary)
	outbox.WriteTextPart(&w, "text/html", fmt.Sprintf(`<!doctype html><html lang="ru"><body style="margin:0;padding:24px;background:#f5f7fb;font-family:Arial,Helvetica,sans-serif;color:#1d273b">
<div style="max-width:520px;margin:0 auto;background:#ffffff;border-radius:8px;padding:28px">
<p style="margin:0 0 16px;font-size:16px">Здравствуйте!</p>
<p style="margin:0 0 16px;font-size:15px;line-height:1.5">%s через Telegram-бота @%s попросили присылать на адрес <b>%s</b> рассылку <b>«%s»</b> (её адрес — %s). Рассылки на %s работают только с согласия получателя, поэтому сначала мы спрашиваем вас.</p>
<p style="margin:24px 0"><a href="%s" style="background:#206bc4;color:#ffffff;text-decoration:none;padding:12px 22px;border-radius:6px;font-size:15px;display:inline-block">Подтвердить подписку</a></p>
<p style="margin:0 0 16px;font-size:14px;line-height:1.5;color:#49566c">Если вы не подписывались — просто ничего не делайте. Без подтверждения адрес в рассылку не попадёт и других писем от неё не будет; через 48 часов запрос удалится сам.</p>
<p style="margin:24px 0 0;font-size:12px;color:#8a94a6">%s — почта и рассылки. Это письмо отправлено автоматически, отвечать на него не нужно.</p>
</div></body></html>`,
		e(when), e(l.BotName), e(l.To), e(l.ListTitle), e(l.ListAddr), e(svc), e(l.confirmURL()), e(svc)))
	fmt.Fprintf(&w, "--%s--\r\n", boundary)
	return []byte(w.String())
}

// Issue is the owner's letter as it goes to one subscriber: from the list,
// replies to the owner, the owner's content intact and a footer with the
// unsubscribe link after it; List-Unsubscribe for the one-click button of
// mail services (RFC 8058).
func Issue(l Letter, raw []byte) ([]byte, error) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("owner's letter: %w", err)
	}
	body, err := io.ReadAll(m.Body)
	if err != nil {
		return nil, err
	}
	var w strings.Builder
	subject := m.Header.Get("Subject")
	l.commonHeaders(&w, subject, l.ListTitle)
	if from := m.Header.Get("From"); from != "" {
		fmt.Fprintf(&w, "Reply-To: %s\r\n", from)
	}
	fmt.Fprintf(&w, "List-Id: %s <%s>\r\n", mime.QEncoding.Encode("utf-8", l.ListTitle), strings.Replace(l.ListAddr, "@", ".", 1))
	fmt.Fprintf(&w, "List-Unsubscribe: <%s>\r\n", l.unsubscribeURL())
	w.WriteString("List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n")
	w.WriteString("Precedence: bulk\r\n")
	boundary := "lunlun-list-" + randomHex(8)
	fmt.Fprintf(&w, "Content-Type: multipart/mixed; boundary=\"%s\"\r\n\r\n", boundary)

	fmt.Fprintf(&w, "--%s\r\n", boundary)
	ct := m.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain; charset=us-ascii"
	}
	fmt.Fprintf(&w, "Content-Type: %s\r\n", ct)
	if cte := m.Header.Get("Content-Transfer-Encoding"); cte != "" {
		fmt.Fprintf(&w, "Content-Transfer-Encoding: %s\r\n", cte)
	}
	w.WriteString("\r\n")
	w.Write(body)
	if !bytes.HasSuffix(body, []byte("\n")) {
		w.WriteString("\r\n")
	}
	fmt.Fprintf(&w, "--%s\r\n", boundary)
	outbox.WriteTextPart(&w, "text/plain", fmt.Sprintf(
		"—\nВы получили это письмо, потому что подписались на рассылку «%s» через Telegram-бота @%s.\n"+
			"Отписаться: %s\n", l.ListTitle, l.BotName, l.unsubscribeURL()))
	fmt.Fprintf(&w, "--%s--\r\n", boundary)
	return []byte(w.String()), nil
}
