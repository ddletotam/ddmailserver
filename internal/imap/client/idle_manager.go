package client

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/ddletotam/ddmailserver/internal/authfail"
	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/oauth"
	"github.com/ddletotam/ddmailserver/internal/tlsverify"
	"github.com/emersion/go-imap"
	idle "github.com/emersion/go-imap-idle"
	imapClient "github.com/emersion/go-imap/client"
)

// idleSessionTTL — предельный возраст одной IDLE-сессии, после которого
// соединение пересоздаётся, даже если с ним всё «хорошо».
//
// Замерено на проде 2026-08-28: сессия ddanilin@appsec.global (Яндекс) висела
// 10 часов без единой ошибки — TCP живой, keepalive отвечает, библиотека честно
// перевыпускает IDLE каждые 25 минут (`idle.Client.LogoutTimeout`), — и при
// этом сервер перестал слать EXISTS: письмо, доставленное в 08:40:25, не
// подняло ни одного уведомления и приехало только плановым синком в 08:43:32.
// Соседний яндексовый аккаунт на той же машине уведомления получал. Отличить
// «тихо, потому что писем нет» от «тихо, потому что канал умер» изнутри
// сессии нечем, поэтому мы её просто не держим дольше TTL: цена — один
// реконнект в 15 минут на аккаунт, выигрыш — мгновенная доставка не пропадает
// до перезапуска сервиса.
const idleSessionTTL = 15 * time.Minute

// idleNetTimeout — предел на подключение и на каждую обычную команду сессии
// (LOGIN, SELECT, LOGOUT). Без него библиотека ждёт ответа бесконечно, а с ней
// и наблюдатель аккаунта: TTL проверяется только внутри цикла IDLE.
const idleNetTimeout = time.Minute

// idleDoneTimeout — сколько ждать ответа сервера на DONE, прежде чем закрыть
// соединение.
const idleDoneTimeout = 30 * time.Second

// errIdleRefresh — плановое завершение сессии по TTL. Не ошибка: не логируется
// как сбой и не наращивает backoff переподключения.
var errIdleRefresh = errors.New("idle session refresh")

// IdleManager maintains persistent IDLE connections to external IMAP servers.
// When a server reports new mail, it triggers an immediate sync instead of
// waiting for the next polling interval.
type IdleManager struct {
	database       *db.DB
	syncCallback   func(account *models.Account)
	googleOAuth    *oauth.GoogleOAuth
	microsoftOAuth *oauth.MicrosoftOAuth
	mu             sync.Mutex
	watchers       map[int64]context.CancelFunc // account ID -> cancel
	ctx            context.Context
	cancel         context.CancelFunc
	// auth gates logins on the account's IMAP credentials (auth_backoff):
	// a rejected password must not be retried by the reconnect loop.
	auth *authfail.Guard
	// authPollInterval: how often a watcher sitting out an auth pause checks
	// whether the pause was lifted (password edited, a sync logged in).
	authPollInterval time.Duration
}

// NewIdleManager creates a new IDLE manager.
func NewIdleManager(database *db.DB) *IdleManager {
	ctx, cancel := context.WithCancel(context.Background())
	var store authfail.Store
	if database != nil {
		store = database
	}
	return &IdleManager{
		database:         database,
		watchers:         make(map[int64]context.CancelFunc),
		ctx:              ctx,
		cancel:           cancel,
		auth:             authfail.NewGuard(store),
		authPollInterval: 30 * time.Second,
	}
}

// SetSyncCallback sets the function called when new mail is detected.
func (m *IdleManager) SetSyncCallback(fn func(account *models.Account)) {
	m.syncCallback = fn
}

// SetOAuthClients sets OAuth clients for token refresh.
func (m *IdleManager) SetOAuthClients(google *oauth.GoogleOAuth, microsoft *oauth.MicrosoftOAuth) {
	m.googleOAuth = google
	m.microsoftOAuth = microsoft
}

// Start runs the IDLE manager. It launches a watcher goroutine per account
// and periodically refreshes the account list.
func (m *IdleManager) Start() {
	log.Printf("IDLE Manager: started")
	m.refreshWatchers()

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			log.Printf("IDLE Manager: shutting down")
			return
		case <-ticker.C:
			m.refreshWatchers()
		}
	}
}

// Stop shuts down all watchers.
func (m *IdleManager) Stop() {
	log.Printf("IDLE Manager: stopping")
	m.cancel()
}

// refreshWatchers starts watchers for new accounts and stops removed/disabled ones.
func (m *IdleManager) refreshWatchers() {
	if m.ctx.Err() != nil {
		return
	}
	accounts, err := m.database.GetAllEnabledAccounts()
	if err != nil {
		log.Printf("IDLE Manager: failed to get accounts: %v", err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Only watch accounts with sync_mode=idle (or empty, which defaults to idle)
	idleIDs := make(map[int64]bool)
	for _, acc := range accounts {
		if acc.SyncMode == "poll" {
			continue
		}
		idleIDs[acc.ID] = true
		if _, exists := m.watchers[acc.ID]; !exists {
			wCtx, wCancel := context.WithCancel(m.ctx)
			m.watchers[acc.ID] = wCancel
			go m.watchAccount(wCtx, acc)
		}
	}

	// Stop watchers for removed/disabled/switched-to-poll accounts
	for id, cancel := range m.watchers {
		if !idleIDs[id] {
			cancel()
			delete(m.watchers, id)
			log.Printf("IDLE Manager: stopped watcher for account %d", id)
		}
	}
}

// watchAccount runs a reconnect loop for a single account.
func (m *IdleManager) watchAccount(ctx context.Context, account *models.Account) {
	m.accountLog(account.ID, "info", "IDLE watcher started for %s", account.Email)
	defer m.accountLog(account.ID, "info", "IDLE watcher stopped for %s", account.Email)

	const baseBackoff = 10 * time.Second
	const maxBackoff = 5 * time.Minute
	backoff := baseBackoff
	// Переживает переподключения: по UIDNEXT прошлой сессии видно, пришло ли
	// письмо, пока соединения не было (см. idleSession).
	sess := &idleSession{}

	for {
		if ctx.Err() != nil {
			return
		}

		// The provider rejected the password: no session until the pause
		// is over. Before this the loop reconnected every 10s…5m forever
		// and each reconnect was one more failed LOGIN on the provider's
		// side — the pattern that gets accounts locked.
		if !m.auth.Allow(authfail.AccountIMAP(account)) {
			if !m.waitAuthPause(ctx, account.ID) {
				return
			}
			fresh, ok := m.reloadAccount(account)
			if !ok {
				return
			}
			account = fresh
			continue
		}

		sess.idleSince = time.Time{}
		err := m.runIdleSession(ctx, account, sess)
		if ctx.Err() != nil {
			return
		}
		if authfail.Is(err) {
			m.auth.Rejected(authfail.AccountIMAP(account), err)
			m.accountLog(account.ID, "error", "%v — login paused, see the account page", err)
			backoff = baseBackoff
			continue
		}

		var idleLen time.Duration
		if !sess.idleSince.IsZero() {
			idleLen = time.Since(sess.idleSince)
		}
		wait, next := reconnectDelay(err, idleLen, backoff, baseBackoff, maxBackoff)
		if err != nil && !errors.Is(err, errIdleRefresh) {
			m.accountLog(account.ID, "error", "%v, reconnecting in %v", err, wait)
		}
		backoff = next

		if wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}

		// Reload account from DB in case credentials changed (e.g. OAuth refresh)
		fresh, ok := m.reloadAccount(account)
		if !ok {
			return
		}
		account = fresh
	}
}

// reloadAccount re-reads the account (credentials may have changed). ok is
// false when the account was disabled and the watcher must stop; a read error
// keeps the old copy.
func (m *IdleManager) reloadAccount(account *models.Account) (*models.Account, bool) {
	fresh, err := m.database.GetAccountByID(account.ID)
	if err != nil {
		log.Printf("IDLE watcher [%s]: failed to reload account: %v", account.Email, err)
		return account, true
	}
	if !fresh.Enabled {
		log.Printf("IDLE watcher [%s]: account disabled, stopping", account.Email)
		return nil, false
	}
	return fresh, true
}

// waitAuthPause sleeps while the account's IMAP login is paused, waking every
// authPollInterval to notice a lifted pause early (password edited, a sync
// logged in). Returns false when ctx is done.
func (m *IdleManager) waitAuthPause(ctx context.Context, accountID int64) bool {
	for {
		wait := m.authPollInterval
		st, err := m.database.GetAuthBackoff(models.AuthSubjectIMAP, accountID)
		if err == nil {
			now := time.Now().UnixMilli()
			if !st.Paused(now) {
				return true
			}
			if left := time.Duration(st.NextAttemptAt-now) * time.Millisecond; left < wait {
				wait = left
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
}

// idleSession — состояние IDLE-наблюдателя одного аккаунта между сессиями.
type idleSession struct {
	// uidNext — UIDNEXT INBOX при последнем SELECT; 0 — сессий ещё не было.
	uidNext uint32
	// idleSince — когда текущая сессия вошла в IDLE; нулевое — не дошла.
	idleSince time.Time
}

// reconnectDelay решает, сколько ждать перед новой IDLE-сессией и каким станет
// backoff. idleLen — сколько сессия пробыла в IDLE (0 — не дошла до него).
// Возвращает (пауза, следующий backoff).
//
// Правила:
//   - плановое обновление по TTL — не сбой: подключаемся немедленно, backoff
//     возвращается к базовому;
//   - сессия, проработавшая в IDLE хотя бы healthyIdle, здорова, и её обрыв —
//     решение сервера, а не наш сбой: переподключаемся через quickReconnect,
//     backoff к базовому. Замерено на проде 2026-11-10: Яндекс закрывает
//     IDLE-соединение (FIN без BYE, через 0,5 с RST) через 25 с … 7 мин,
//     в среднем через 2,5 мин, у разных аккаунтов почти одновременно — у него
//     ротируются узлы. Прежнее правило («здорова, если прожила 2 мин»)
//     удваивало паузу до 5 минут, и ~16% суток ящик был без IDLE;
//   - сбой до IDLE (connect, login, select) — обычное удвоение до потолка.
func reconnectDelay(err error, idleLen, current, base, max time.Duration) (time.Duration, time.Duration) {
	const healthyIdle = 10 * time.Second
	const quickReconnect = 2 * time.Second

	if errors.Is(err, errIdleRefresh) {
		return 0, base
	}
	if idleLen >= healthyIdle {
		return quickReconnect, base
	}
	next := current * 2
	if next > max {
		next = max
	}
	return current, next
}

// refreshOAuthToken refreshes the OAuth token for an account if needed.
// If force is true, skips the expiry check and always refreshes. Delegates
// to the shared oauth.AccountTokenRefresher.
func (m *IdleManager) refreshOAuthToken(account *models.Account, force bool) error {
	refresher := oauth.NewAccountTokenRefresher(m.googleOAuth, m.microsoftOAuth, m.database)
	refreshed, err := refresher.Refresh(account, force)
	if err != nil {
		return err
	}
	if refreshed {
		m.accountLog(account.ID, "info", "OAuth token refreshed, new expiry: %v", account.OAuthTokenExpiry)
	}
	return nil
}

// runIdleSession connects, authenticates, selects INBOX and enters an
// IDLE loop. Returns on any error (caller will reconnect).
func (m *IdleManager) runIdleSession(ctx context.Context, account *models.Account, sess *idleSession) error {
	// Refresh OAuth token before connecting (only if near expiry)
	if account.IsOAuth() {
		if err := m.refreshOAuthToken(account, false); err != nil {
			return fmt.Errorf("oauth refresh: %w", err)
		}
	}

	addr := fmt.Sprintf("%s:%d", account.IMAPHost, account.IMAPPort)

	var conn *imapClient.Client
	var err error

	dialer := &net.Dialer{Timeout: idleNetTimeout}
	if account.IMAPTLS {
		conn, err = imapClient.DialWithDialerTLS(dialer, addr, tlsverify.Config(account.IMAPHost))
	} else {
		// Тот же обязательный STARTTLS, что и в клиенте синка: IDLE-сессия
		// логинится теми же учётными данными и не имеет права уронить их в
		// открытый текст.
		conn, err = imapClient.DialWithDialer(dialer, addr)
		if err == nil {
			conn.Timeout = idleNetTimeout
			if tlsErr := upgradeStartTLS(conn, account.IMAPHost); tlsErr != nil {
				conn.Logout()
				return tlsErr
			}
		}
	}
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	conn.Timeout = idleNetTimeout
	defer conn.Logout()

	// Authenticate (with one forced-refresh retry on OAuth failure,
	// since Google can silently invalidate tokens even before their stated expiry)
	if account.IsOAuth() {
		if authErr := oauthAuthenticate(conn, account); authErr != nil {
			m.accountLog(account.ID, "info", "OAuth auth failed (%v), forcing token refresh and retrying", authErr)
			if rerr := m.refreshOAuthToken(account, true); rerr != nil {
				return fmt.Errorf("auth retry refresh: %w", rerr)
			}
			if authErr2 := oauthAuthenticate(conn, account); authErr2 != nil {
				return fmt.Errorf("auth after refresh: %w", authfail.MarkLoginRefusal(authErr2))
			}
		}
	} else {
		if err := conn.Login(account.IMAPUsername, account.IMAPPassword); err != nil {
			return fmt.Errorf("login: %w", authfail.MarkLoginRefusal(err))
		}
	}
	m.auth.Accepted(authfail.AccountIMAP(account))

	// Select INBOX
	mbox, err := conn.Select("INBOX", false)
	if err != nil {
		return fmt.Errorf("select INBOX: %w", err)
	}
	// IDLE сообщает только о том, что случилось после его начала. Письмо,
	// пришедшее, пока соединения не было, видно по сдвигу UIDNEXT. Если в
	// прошлой сессии письмо уже пришло через IDLE, сдвиг даст один лишний
	// инкрементальный синк — дёшево, а пропуск письма до резервного цикла
	// (5 минут) — нет.
	missed := sess.uidNext != 0 && mbox.UidNext != 0 && mbox.UidNext != sess.uidNext
	if mbox.UidNext != 0 {
		sess.uidNext = mbox.UidNext
	}
	if missed && m.syncCallback != nil {
		m.accountLog(account.ID, "info", "INBOX changed while reconnecting (UIDNEXT moved), triggering sync")
		m.syncCallback(account)
	}

	return runIdleLoop(ctx, conn, idleLoop{
		addr:        addr,
		ttl:         idleSessionTTL,
		doneTimeout: idleDoneTimeout,
		logf: func(format string, args ...interface{}) {
			m.accountLog(account.ID, "info", format, args...)
		},
		onIdle: func() { sess.idleSince = time.Now() },
		onMail: func() {
			if m.syncCallback != nil {
				m.syncCallback(account)
			}
		},
	})
}

// idleLoop — параметры цикла IDLE одной сессии.
type idleLoop struct {
	addr string
	ttl  time.Duration
	// doneTimeout — предел ожидания ответа на DONE, дальше соединение рвём.
	doneTimeout time.Duration
	logf        func(format string, args ...interface{})
	onIdle      func() // сессия вошла в IDLE
	onMail      func() // сервер сообщил о новой почте
}

// runIdleLoop держит IDLE на соединении с выбранным INBOX до ошибки, отмены
// ctx или истечения ttl (errIdleRefresh).
func runIdleLoop(ctx context.Context, conn *imapClient.Client, l idleLoop) error {
	updates := watchUpdates(conn)

	idleClient := idle.NewClient(conn)

	supported, err := idleClient.SupportIdle()
	if err != nil {
		return fmt.Errorf("check IDLE support: %w", err)
	}

	if supported {
		l.logf("connected to %s, server supports IDLE", l.addr)
	} else {
		l.logf("connected to %s, no IDLE support — using NOOP polling", l.addr)
	}

	l.onIdle()

	// Возраст сессии считаем от установленного соединения: по его истечении
	// выходим и подключаемся заново (см. idleSessionTTL).
	expiry := time.NewTimer(l.ttl)
	defer expiry.Stop()

	// Предел на команду не для IDLE: она длится, пока её не остановят.
	cmdTimeout := conn.Timeout
	conn.Timeout = 0
	defer func() { conn.Timeout = cmdTimeout }()

	// Main IDLE/poll loop
	for {
		if ctx.Err() != nil {
			return nil
		}

		stop := make(chan struct{})
		idleDone := make(chan error, 1)

		go func() {
			if supported {
				idleDone <- idleClient.Idle(stop)
			} else {
				idleDone <- idleClient.IdleWithFallback(stop, 2*time.Minute)
			}
		}()

		// stopIdle завершает IDLE; молчащему на DONE серверу закрывает
		// соединение — тогда idleDone вернётся с ошибкой.
		stopIdle := func() {
			close(stop)
			select {
			case <-idleDone:
			case <-time.After(l.doneTimeout):
				l.logf("сервер не ответил на DONE за %v, соединение закрыто", l.doneTimeout)
				_ = conn.Terminate()
				<-idleDone
			}
		}

		// Wait for mailbox update, error, or shutdown
		select {
		case <-ctx.Done():
			stopIdle()
			return nil

		case <-expiry.C:
			// Сессия отжила своё — закрываемся и переподключаемся, не
			// дожидаясь ошибки, которой может и не быть никогда.
			stopIdle()
			l.logf("плановое обновление IDLE-сессии (%v)", l.ttl)
			return errIdleRefresh

		case <-updates.mail:
			// Stop IDLE so we can issue commands again
			stopIdle()
			// Всё, что пришло до начала синка, он и заберёт: второй
			// сигнал из той же пачки (EXISTS + RECENT) не нужен.
			select {
			case <-updates.mail:
			default:
			}
			l.logf("new mail detected, triggering sync")
			l.onMail()

		case err := <-idleDone:
			// IDLE ended unexpectedly (connection lost)
			if err == nil {
				// Idle returned nil without us closing stop — shouldn't happen, reconnect
				return fmt.Errorf("idle returned unexpectedly")
			}
			// Причину сервер называет в «* BYE …», а ошибка Idle — просто
			// «connection closed». Без текста BYE не отличить решение
			// сервера от обрыва TCP.
			if bye := updates.byeReason(500 * time.Millisecond); bye != "" {
				return fmt.Errorf("idle: %w (server BYE: %s)", err, bye)
			}
			return fmt.Errorf("idle: %w (no BYE from server)", err)
		}
	}
}

// updateWatcher — непрерывный читатель обновлений соединения.
//
// Библиотека пишет в Updates из своего читателя сокета: если канал полон, он
// встаёт, и ни одна команда больше не завершится. Поэтому читать надо всё
// время жизни соединения, а не только пока цикл ждёт событий. Раньше, пока
// цикл ждал завершения IDLE, канал на 16 мест никто не читал, и пачка
// обновлений (удалили или пометили много писем разом) вешала наблюдателя
// навсегда — без ошибок в журнале, с почтой только по резервному синку.
type updateWatcher struct {
	mail   chan struct{} // ёмкость 1: «в ящике что-то изменилось»
	closed chan struct{} // соединение закончилось, bye больше не изменится
	bye    string        // читать только после closed
}

// watchUpdates подключает читателя к соединению; он живёт до его закрытия.
func watchUpdates(conn *imapClient.Client) *updateWatcher {
	w := &updateWatcher{mail: make(chan struct{}, 1), closed: make(chan struct{})}
	ch := make(chan imapClient.Update, 16)
	conn.Updates = ch
	go func() {
		defer close(w.closed)
		for {
			select {
			case upd := <-ch:
				w.handle(upd)
			case <-conn.LoggedOut():
				// Читатель сокета закончил — дочитываем остаток.
				for {
					select {
					case upd := <-ch:
						w.handle(upd)
					default:
						return
					}
				}
			}
		}
	}()
	return w
}

func (w *updateWatcher) handle(upd imapClient.Update) {
	switch u := upd.(type) {
	case *imapClient.MailboxUpdate:
		select {
		case w.mail <- struct{}{}:
		default:
		}
	case *imapClient.StatusUpdate:
		if u.Status != nil && u.Status.Type == imap.StatusRespBye {
			w.bye = statusText(u.Status)
		}
	}
}

// byeReason — текст «* BYE» закончившегося соединения; "" — его не было или
// соединение не закончилось за wait.
func (w *updateWatcher) byeReason(wait time.Duration) string {
	select {
	case <-w.closed:
		return w.bye
	case <-time.After(wait):
		return ""
	}
}

// statusText — текст статусного ответа вместе с кодом, если он есть.
func statusText(st *imap.StatusResp) string {
	if st.Code != "" {
		return fmt.Sprintf("[%s] %s", st.Code, st.Info)
	}
	return st.Info
}

// WatchedAccounts returns the number of accounts currently being watched.
func (m *IdleManager) WatchedAccounts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.watchers)
}

// accountLog writes a log entry for an account (both to stderr and DB).
func (m *IdleManager) accountLog(accountID int64, level, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if level == "error" {
		log.Printf("IDLE [account %d]: ERROR: %s", accountID, msg)
	} else {
		log.Printf("IDLE [account %d]: %s", accountID, msg)
	}
	if err := m.database.AddAccountLog(accountID, level, msg); err != nil {
		log.Printf("IDLE [account %d]: failed to write log to DB: %v", accountID, err)
	}
}
