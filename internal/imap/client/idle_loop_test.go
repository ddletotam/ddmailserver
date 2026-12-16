package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	imapClient "github.com/emersion/go-imap/client"
)

// idleServer — IMAP-сервер на один сеанс: вход, SELECT, дальше onIdle пишет в
// соединение после каждого IDLE. ackDone=false — сервер не отвечает на DONE.
func idleServer(t *testing.T, ackDone bool, onIdle func(c net.Conn, n int)) *imapClient.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1 IDLE] ready\r\n")
		r := bufio.NewScanner(c)
		idleTag, idles := "", 0
		for r.Scan() {
			line := r.Text()
			if line == "DONE" {
				if ackDone {
					fmt.Fprintf(c, "%s OK IDLE done\r\n", idleTag)
				}
				continue
			}
			tag, cmd, _ := strings.Cut(line, " ")
			switch strings.ToUpper(strings.Fields(cmd)[0]) {
			case "CAPABILITY":
				fmt.Fprintf(c, "* CAPABILITY IMAP4rev1 IDLE\r\n%s OK done\r\n", tag)
			case "SELECT":
				fmt.Fprintf(c, "* 100 EXISTS\r\n* OK [UIDNEXT 101] next\r\n%s OK [READ-WRITE] done\r\n", tag)
			case "IDLE":
				idleTag = tag
				idles++
				fmt.Fprint(c, "+ idling\r\n")
				onIdle(c, idles)
			case "LOGOUT":
				fmt.Fprintf(c, "* BYE bye\r\n%s OK done\r\n", tag)
				return
			default:
				fmt.Fprintf(c, "%s OK done\r\n", tag)
			}
		}
	}()
	conn, err := imapClient.Dial(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Terminate() })
	if err := conn.Login("u", "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Select("INBOX", false); err != nil {
		t.Fatal(err)
	}
	return conn
}

// runLoop запускает цикл и требует, чтобы он вернулся за limit.
func runLoop(t *testing.T, conn *imapClient.Client, ttl, limit time.Duration) (mails int, err error) {
	t.Helper()
	mail := make(chan struct{}, 100)
	done := make(chan error, 1)
	go func() {
		done <- runIdleLoop(context.Background(), conn, idleLoop{
			addr:        "test",
			ttl:         ttl,
			doneTimeout: 200 * time.Millisecond,
			logf:        t.Logf,
			onIdle:      func() {},
			onMail:      func() { mail <- struct{}{} },
		})
	}()
	select {
	case err = <-done:
		return len(mail), err
	case <-time.After(limit):
		t.Fatalf("цикл IDLE завис: не вернулся за %v", limit)
		return 0, nil
	}
}

// TestIdleLoop_BurstOfUpdates: вместе с новым письмом сервер присылает пачку
// обновлений больше буфера канала (удалили или пометили много писем сразу).
// Пока цикл ждал завершения IDLE, канал никто не читал, читатель библиотеки
// вставал навсегда, а с ним и наблюдатель аккаунта. На проде 2026-12-16 так
// выглядел ddanilin@appsec.global: ни одной IDLE-строки в журнале с 10.12,
// почта — только резервным синком раз в 5 минут.
func TestIdleLoop_BurstOfUpdates(t *testing.T) {
	conn := idleServer(t, true, func(c net.Conn, n int) {
		if n > 1 {
			return
		}
		var b strings.Builder
		b.WriteString("* 101 EXISTS\r\n")
		for i := 1; i <= 200; i++ {
			fmt.Fprintf(&b, "* %d FETCH (FLAGS (\\Seen))\r\n", i)
		}
		fmt.Fprint(c, b.String())
	})
	mails, err := runLoop(t, conn, time.Second, 5*time.Second)
	if !errors.Is(err, errIdleRefresh) {
		t.Errorf("err = %v, ожидалось плановое обновление", err)
	}
	if mails != 1 {
		t.Errorf("сигналов о почте = %d, ожидался 1", mails)
	}
}

// TestIdleLoop_SilentOnDone: сервер не отвечает на DONE — соединение рвётся, а
// не ждёт вечно.
func TestIdleLoop_SilentOnDone(t *testing.T) {
	conn := idleServer(t, false, func(net.Conn, int) {})
	if _, err := runLoop(t, conn, 100*time.Millisecond, 5*time.Second); !errors.Is(err, errIdleRefresh) {
		t.Errorf("err = %v, ожидалось плановое обновление", err)
	}
}

// TestIdleLoop_ByeReason: причина из «* BYE» попадает в ошибку, обрыв без BYE
// назван обрывом.
func TestIdleLoop_ByeReason(t *testing.T) {
	for _, tc := range []struct{ name, send, want string }{
		{"BYE", "* BYE Autologout\r\n", "server BYE: Autologout"},
		{"обрыв", "", "no BYE from server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := idleServer(t, true, func(c net.Conn, _ int) {
				fmt.Fprint(c, tc.send)
				_ = c.Close()
			})
			_, err := runLoop(t, conn, 5*time.Second, 3*time.Second)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, ожидалось «%s»", err, tc.want)
			}
		})
	}
}
