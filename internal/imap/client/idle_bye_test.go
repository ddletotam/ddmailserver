package client

import (
	"testing"
	"time"

	"github.com/emersion/go-imap"
	imapClient "github.com/emersion/go-imap/client"
)

func TestByeReason(t *testing.T) {
	w := &updateWatcher{mail: make(chan struct{}, 1), closed: make(chan struct{})}
	if got := w.byeReason(10 * time.Millisecond); got != "" {
		t.Fatalf("соединение живо: got %q", got)
	}
	w.handle(&imapClient.MailboxUpdate{})
	w.handle(&imapClient.StatusUpdate{Status: &imap.StatusResp{Tag: "*", Type: imap.StatusRespBye, Code: "UNAVAILABLE", Info: "Too many connections"}})
	close(w.closed)
	if got := w.byeReason(100 * time.Millisecond); got != "[UNAVAILABLE] Too many connections" {
		t.Fatalf("got %q", got)
	}
}
