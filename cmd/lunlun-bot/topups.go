package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// topups: paid top-ups the server did not take yet (it was down or failing).
// Kept in a file and retried, so a payment is never left only in a log line
// (review 2026-11-28). The charge id makes crediting twice impossible.
type topups struct {
	path string
	mu   sync.Mutex
	list []pendingTopUp
}

type pendingTopUp struct {
	Chat   int64  `json:"chat"`
	Tg     int64  `json:"tg"`
	Amount int    `json:"amount"`
	Charge string `json:"charge"`
}

func loadTopUps(path string) *topups {
	t := &topups{path: path}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &t.list); err != nil {
			log.Printf("topups %s: %v", path, err)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("topups %s: %v", path, err)
	}
	return t
}

func (t *topups) add(p pendingTopUp) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.list = append(t.list, p)
	t.saveLocked()
}

func (t *topups) snapshot() []pendingTopUp {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]pendingTopUp(nil), t.list...)
}

func (t *topups) remove(charge string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	keep := t.list[:0]
	for _, p := range t.list {
		if p.Charge != charge {
			keep = append(keep, p)
		}
	}
	t.list = keep
	t.saveLocked()
}

func (t *topups) saveLocked() {
	if t.path == "" {
		return
	}
	raw, _ := json.Marshal(t.list)
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		log.Printf("topups: %v", err)
		return
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("topups: %v", err)
		return
	}
	if err := os.Rename(tmp, t.path); err != nil {
		log.Printf("topups: %v", err)
	}
}

// retryTopUps credits the waiting top-ups every minute.
func (b *bot) retryTopUps(ctx context.Context) {
	for ctx.Err() == nil {
		b.retryTopUpsOnce(ctx)
		sleep(ctx, time.Minute)
	}
}

func (b *bot) retryTopUpsOnce(ctx context.Context) {
	for _, p := range b.topups.snapshot() {
		bal, err := b.api.topUp(ctx, p.Tg, p.Amount, p.Charge)
		switch code := errCode(err); {
		case err == nil:
			b.topups.remove(p.Charge)
			b.say(ctx, p.Chat, fmt.Sprintf("Пополнение на %d ⭐ зачислено, баланс: %d ⭐.", p.Amount, bal), nil)
		case code == "not_found" || code == "banned" || code == "bad_request":
			b.topups.remove(p.Charge)
			if rerr := b.tg.refundStars(ctx, p.Tg, p.Charge); rerr != nil {
				log.Printf("refund %s: %v", p.Charge, rerr)
				b.say(ctx, p.Chat, "Пополнение не удалось зачислить. Мы вернём звёзды вручную — напишите /paysupport.", nil)
				continue
			}
			b.say(ctx, p.Chat, "Пополнение не удалось зачислить, звёзды возвращены.", nil)
		default:
			log.Printf("top-up %s still waiting: %v", p.Charge, err)
			return // the server is still down: try the rest next time
		}
	}
}
