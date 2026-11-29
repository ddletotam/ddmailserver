package lists

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/ddletotam/ddmailserver/internal/db"
)

type fakeStore struct {
	mu       sync.Mutex
	ds       []db.ListDelivery
	finished map[int64]string
	deferred []int64
}

func (f *fakeStore) ClaimListDeliveries(int) ([]db.ListDelivery, error) {
	d := f.ds
	f.ds = nil
	return d, nil
}
func (f *fakeStore) ListIssueRaw(int64) ([]byte, error) {
	return []byte("From: o@example.com\r\nSubject: s\r\n\r\nx\r\n"), nil
}
func (f *fakeStore) FinishListDelivery(d db.ListDelivery, err error, kind string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished[d.ID] = kind
	return nil
}
func (f *fakeStore) DeferListDeliveries(ids []int64) error {
	f.deferred = append(f.deferred, ids...)
	return nil
}

func TestSenderPacesPerDomain(t *testing.T) {
	st := &fakeStore{finished: map[int64]string{}}
	for i := 0; i < 30; i++ {
		st.ds = append(st.ds, db.ListDelivery{ID: int64(i + 1), IssueID: 1, Email: fmt.Sprintf("u%d@gmail.com", i),
			Token: "tok", ListAddr: "news@example.com", ListTitle: "N"})
	}
	st.ds = append(st.ds, db.ListDelivery{ID: 99, IssueID: 1, Email: "x@mail.ru", Token: "tok", ListAddr: "news@example.com", ListTitle: "N"})
	var mu sync.Mutex
	sent := 0
	s := &Sender{Store: st, BaseURL: "https://mail.example", BotName: "bot",
		External: func(from string, to []string, msg []byte, helo string, ip net.IP) map[string]error {
			mu.Lock()
			sent++
			mu.Unlock()
			return map[string]error{to[0]: nil}
		}}
	s.Run(context.Background())
	if sent != perDomain+1 || len(st.deferred) != 30-perDomain {
		t.Fatalf("sent %d, deferred %d", sent, len(st.deferred))
	}
}
