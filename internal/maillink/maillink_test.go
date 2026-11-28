package maillink

import (
	"testing"
	"time"
)

func TestTicket(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	st := NewState()
	tok := Sign(secret, 42, AudLunlun, st, now)
	v := NewVerifier(secret)
	if _, err := v.Verify(tok, AudLunlun, NewState(), now); err == nil {
		t.Fatal("a ticket was accepted by a browser that did not start the sign-in")
	}
	if _, err := v.Verify(tok, AudMail, st, now); err == nil {
		t.Fatal("a ticket for one side was accepted by the other")
	}
	if u, err := v.Verify(tok, AudLunlun, st, now); err != nil || u != 42 {
		t.Fatalf("Verify = %d, %v", u, err)
	}
	if _, err := v.Verify(tok, AudLunlun, st, now); err == nil {
		t.Fatal("a ticket was accepted twice")
	}
	if _, err := NewVerifier(secret).Verify(Sign(secret, 1, AudMail, st, now), AudMail, st, now.Add(2*TicketTTL)); err == nil {
		t.Fatal("an expired ticket was accepted")
	}
	if _, err := NewVerifier([]byte("other-secret-other-secret-other!")).Verify(Sign(secret, 1, AudMail, st, now), AudMail, st, now); err == nil {
		t.Fatal("a ticket signed with another secret was accepted")
	}
	if _, err := v.Verify(tok[:len(tok)-2]+"xx", AudLunlun, st, now); err == nil {
		t.Fatal("a forged signature was accepted")
	}
	if _, err := NewVerifier(secret).Verify(Sign(secret, 1, AudMail, "", now), AudMail, "", now); err == nil {
		t.Fatal("a ticket without a state was accepted")
	}
}
