package worker

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
)

func TestComposeNotice(t *testing.T) {
	raw := composeNotice("lunlun.email", "me@lunlun.email", db.UserNotice{ID: 5, Kind: "space_full", Text: "Место закончилось"}, time.Unix(0, 0))
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if !strings.Contains(subj, "Место закончилось") || !strings.Contains(m.Header.Get("From"), "noreply@lunlun.email") {
		t.Fatalf("headers: %q %q", subj, m.Header.Get("From"))
	}
	if m.Header.Get("Message-Id") == "" {
		t.Fatal("no Message-ID")
	}
	body, _ := io.ReadAll(m.Body)
	if len(body) == 0 {
		t.Fatal("empty body")
	}
}
