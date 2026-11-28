package main

import (
	"context"
	"fmt"
	"html"
	"log"
	"strings"
	"sync"
	"time"
)

// messenger is the part of Telegram the bot uses (fake in tests).
type messenger interface {
	getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error)
	send(ctx context.Context, chatID int64, text string, kb *keyboard) (int64, error)
	deleteMessage(ctx context.Context, chatID, messageID int64) error
	dropKeyboard(ctx context.Context, chatID, messageID int64) error
	answerCallback(ctx context.Context, id string) error
	setCommands(ctx context.Context, cmds []command) error
	sendStarsInvoice(ctx context.Context, chat int64, title, description, payload string, stars int) error
	answerPreCheckout(ctx context.Context, id string, ok bool, errText string) error
	refundStars(ctx context.Context, user int64, chargeID string) error
}

// accounts is the mail server's bot API (fake in tests).
type accounts interface {
	getAccount(ctx context.Context, tg int64) (*account, error)
	checkLogin(ctx context.Context, login string) (*loginCheck, error)
	createAccount(ctx context.Context, tg int64, login, lang string) (*account, error)
	resetPassword(ctx context.Context, tg int64) (*account, error)
	notices(ctx context.Context) ([]notice, error)
	noticeSent(ctx context.Context, id int64) error
	billing(ctx context.Context, tg int64) (*billing, error)
	enable(ctx context.Context, tg int64, code string) (*enableResult, error)
	cancel(ctx context.Context, tg int64, code string) (int64, error)
	topUp(ctx context.Context, tg int64, amount int, charge string) (int, error)
	refundable(ctx context.Context, tg int64) ([]topUp, error)
	reserveRefund(ctx context.Context, tg int64, charge string) (int, error)
	cancelRefund(ctx context.Context, tg int64, charge string) error
	listInfo(ctx context.Context, code string) (*listInfo, error)
	subscribe(ctx context.Context, code string, tg int64, email string, own bool) (*subscribeResult, error)
	listSubscriptions(ctx context.Context, tg int64) ([]listSubscription, error)
	unsubscribe(ctx context.Context, tg, id int64) error
}

var botCommands = []command{
	{"start", "Мой адрес / регистрация"},
	{"password", "Новый пароль"},
	{"settings", "Настройки почтовых программ"},
	{"balance", "Баланс и платные возможности"},
	{"lists", "Мои подписки на рассылки"},
	{"refund", "Вернуть неизрасходованные звёзды"},
	{"paysupport", "Вопросы по оплате"},
	{"help", "Помощь"},
}

// Callback data.
const (
	cbAccept     = "accept"
	cbCreate     = "create:"
	cbOtherLogin = "other"
	cbPassword   = "password"
	cbPasswordOK = "password-ok"
	cbSettings   = "settings"
	cbFeatures   = "features"
	cbEnable     = "enable:"
	cbCancel     = "cancel:"
	cbTopUp      = "topup:"
	cbRefund     = "refund"
	cbRefundDo   = "refund:"
)

type bot struct {
	cfg config
	tg  messenger
	api accounts

	mu sync.Mutex
	// awaitingLogin: users who accepted the terms and are choosing a login.
	awaitingLogin map[int64]bool
	// awaitingEmail: users subscribing to a list (code) who are to send the
	// address.
	awaitingEmail map[int64]string
	// lastAction throttles a user to one action per second.
	lastAction map[int64]time.Time
	// del: password messages waiting to be deleted (deletions.go).
	del *deletions
	// topups: paid top-ups waiting to be credited (topups.go).
	topups *topups
}

func newBot(c config, tg messenger, api accounts) *bot {
	return &bot{cfg: c, tg: tg, api: api, awaitingLogin: map[int64]bool{}, awaitingEmail: map[int64]string{}, lastAction: map[int64]time.Time{},
		del: loadDeletions(c.stateDir + "/deletions.json"), topups: loadTopUps(c.stateDir + "/topups.json")}
}

func (b *bot) run(ctx context.Context) {
	go b.deliverNotices(ctx)
	go b.runDeletions(ctx)
	go b.retryTopUps(ctx)
	var offset int64
	for ctx.Err() == nil {
		ups, err := b.tg.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("getUpdates: %v", err)
				sleep(ctx, 5*time.Second)
			}
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			b.handle(ctx, u)
		}
	}
}

// deliverNotices forwards the server's messages for people (sending stopped,
// subscription ending, ...): the server can't reach Telegram itself.
func (b *bot) deliverNotices(ctx context.Context) {
	for ctx.Err() == nil {
		b.deliverNoticesOnce(ctx)
		sleep(ctx, 30*time.Second)
	}
}

func (b *bot) deliverNoticesOnce(ctx context.Context) {
	ns, err := b.api.notices(ctx)
	if err != nil {
		log.Printf("notices: %v", err)
		return
	}
	for _, n := range ns {
		// A private chat with a user has the user's id. A user who never
		// started the bot or blocked it can't be written to: the notice is
		// marked sent anyway, so one dead chat doesn't jam the queue.
		if _, err := b.tg.send(ctx, n.TgUserID, html.EscapeString(n.Text), nil); err != nil {
			log.Printf("notice %d (%s) to %d: %v", n.ID, n.Kind, n.TgUserID, err)
		}
		if err := b.api.noticeSent(ctx, n.ID); err != nil {
			log.Printf("notice %d sent: %v", n.ID, err)
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (b *bot) handle(ctx context.Context, u tgUpdate) {
	switch {
	case u.PreCheckout != nil:
		// Answered within 10 seconds or Telegram cancels the payment — no
		// throttling here.
		b.preCheckout(ctx, u.PreCheckout)
	case u.Message != nil && u.Message.SuccessfulPayment != nil && u.Message.From != nil:
		b.paid(ctx, u.Message.Chat.ID, *u.Message.From, u.Message.SuccessfulPayment)
	case u.Message != nil:
		m := u.Message
		// Private chats only: a password must never land in a group.
		if m.Chat.Type != "private" || m.From == nil || m.From.IsBot || !b.allow(m.From.ID) {
			return
		}
		b.onText(ctx, m.Chat.ID, *m.From, strings.TrimSpace(m.Text))
	case u.CallbackQuery != nil:
		q := u.CallbackQuery
		if err := b.tg.answerCallback(ctx, q.ID); err != nil {
			log.Printf("answerCallback: %v", err)
		}
		if q.Message == nil || q.Message.Chat.Type != "private" || !b.allow(q.From.ID) {
			return
		}
		if err := b.tg.dropKeyboard(ctx, q.Message.Chat.ID, q.Message.MessageID); err != nil {
			log.Printf("dropKeyboard: %v", err)
		}
		b.onButton(ctx, q.Message.Chat.ID, q.From, q.Data)
	}
}

func (b *bot) allow(user int64) bool {
	if len(b.cfg.allow) > 0 && !b.cfg.allow[user] {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if now.Sub(b.lastAction[user]) < time.Second {
		return false
	}
	b.lastAction[user] = now
	return true
}

func (b *bot) setAwaiting(user int64, v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v {
		b.awaitingLogin[user] = true
	} else {
		delete(b.awaitingLogin, user)
	}
}

func (b *bot) awaiting(user int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.awaitingLogin[user]
}

func (b *bot) onText(ctx context.Context, chat int64, from tgUser, text string) {
	cmd, arg, _ := strings.Cut(text, " ")
	cmd = strings.ToLower(strings.SplitN(cmd, "@", 2)[0])
	if strings.HasPrefix(cmd, "/") {
		b.setAwaitingEmail(from.ID, "")
	}
	switch cmd {
	case "/start":
		b.setAwaiting(from.ID, false)
		if code, ok := strings.CutPrefix(strings.TrimSpace(arg), listStartPrefix); ok && code != "" {
			b.offerList(ctx, chat, from, code)
			return
		}
		b.start(ctx, chat, from)
		return
	case "/lists":
		b.showListSubscriptions(ctx, chat, from)
		return
	case "/password":
		b.askPassword(ctx, chat, from)
		return
	case "/settings":
		b.say(ctx, chat, b.settingsText(""), nil)
		return
	case "/help":
		b.say(ctx, chat, b.helpText(), nil)
		return
	case "/balance", "/features":
		b.showBalance(ctx, chat, from)
		return
	case "/refund":
		b.showRefunds(ctx, chat, from)
		return
	case "/paysupport":
		b.say(ctx, chat, b.paySupportText(), nil)
		return
	}
	if code := b.awaitedList(from.ID); code != "" {
		b.subscribeTo(ctx, chat, from, code, text, false)
		return
	}
	if b.awaiting(from.ID) {
		b.proposeLogin(ctx, chat, text)
		return
	}
	b.start(ctx, chat, from)
}

func (b *bot) onButton(ctx context.Context, chat int64, from tgUser, data string) {
	switch {
	case data == cbAccept || data == cbOtherLogin:
		b.setAwaiting(from.ID, true)
		b.say(ctx, chat, loginPrompt, nil)
	case strings.HasPrefix(data, cbCreate):
		b.create(ctx, chat, from, strings.TrimPrefix(data, cbCreate))
	case data == cbPassword:
		b.askPassword(ctx, chat, from)
	case data == cbPasswordOK:
		b.resetPassword(ctx, chat, from)
	case data == cbSettings:
		b.say(ctx, chat, b.settingsText(""), nil)
	case data == cbFeatures:
		b.showBalance(ctx, chat, from)
	case strings.HasPrefix(data, cbEnable):
		b.enable(ctx, chat, from, strings.TrimPrefix(data, cbEnable))
	case strings.HasPrefix(data, cbCancel):
		b.cancelFeature(ctx, chat, from, strings.TrimPrefix(data, cbCancel))
	case strings.HasPrefix(data, cbTopUp):
		b.askTopUp(ctx, chat, from, strings.TrimPrefix(data, cbTopUp))
	case data == cbRefund:
		b.showRefunds(ctx, chat, from)
	case strings.HasPrefix(data, cbListOwn):
		b.subscribeTo(ctx, chat, from, strings.TrimPrefix(data, cbListOwn), "", true)
	case strings.HasPrefix(data, cbListOther):
		b.setAwaitingEmail(from.ID, strings.TrimPrefix(data, cbListOther))
		b.say(ctx, chat, "Пришлите адрес почты, на который присылать письма. На него придёт письмо со ссылкой для подтверждения.", nil)
	case strings.HasPrefix(data, cbListOff):
		b.unsubscribeList(ctx, chat, from, strings.TrimPrefix(data, cbListOff))
	case strings.HasPrefix(data, cbRefundDo):
		b.refund(ctx, chat, from, strings.TrimPrefix(data, cbRefundDo))
	}
}

// start: the account if there is one, otherwise the terms.
func (b *bot) start(ctx context.Context, chat int64, from tgUser) {
	a, err := b.api.getAccount(ctx, from.ID)
	switch {
	case err == nil:
		b.showAccount(ctx, chat, a)
	case errCode(err) == "not_found":
		b.say(ctx, chat, fmt.Sprintf(
			"Здравствуйте! Это регистрация в почте <b>lunlun.email</b>.\n\n"+
				"Бесплатно — один адрес вида <code>логин@lunlun.email</code> на аккаунт Telegram. "+
				"Войти в почту можно из приложения DDMail или любой почтовой программы. "+
				"Дополнительные возможности — ещё ящики, другие ящики, +10 ГБ — подключаются здесь же: пополняете баланс звёздами, возможности оплачиваются с него помесячно.\n\n"+
				"Перед регистрацией прочитайте <a href=\"%s/terms.html\">условия использования</a> "+
				"и <a href=\"%s/privacy.html\">политику конфиденциальности</a>.",
			b.cfg.siteURL, b.cfg.siteURL),
			&keyboard{Rows: [][]button{{{Text: "Принимаю условия", Data: cbAccept}}}})
	case errCode(err) == "banned":
		b.say(ctx, chat, bannedText, nil)
	default:
		b.fail(ctx, chat, err)
	}
}

func (b *bot) showAccount(ctx context.Context, chat int64, a *account) {
	b.say(ctx, chat, fmt.Sprintf("Ваш адрес: <code>%s</code>", html.EscapeString(a.Address)),
		&keyboard{Rows: [][]button{
			{{Text: "Баланс и платные возможности", Data: cbFeatures}},
			{{Text: "Новый пароль", Data: cbPassword}},
			{{Text: "Настройки почтовых программ", Data: cbSettings}},
			{{Text: "Кабинет: домены и ящики", URL: "https://mail.lunlun.email/domains"}},
			{{Text: "Приложение DDMail", URL: b.cfg.siteURL + "/apps.html"}},
		}})
}

const loginPrompt = "Придумайте логин — он станет адресом <code>логин@lunlun.email</code>.\n\n" +
	"3–32 символа: латинские буквы, цифры, точка, дефис, подчёркивание. Начинается с буквы."

const bannedText = "Доступ к регистрации для этого аккаунта закрыт."

func (b *bot) proposeLogin(ctx context.Context, chat int64, text string) {
	c, err := b.api.checkLogin(ctx, text)
	if err != nil {
		b.fail(ctx, chat, err)
		return
	}
	if !c.Available {
		b.say(ctx, chat, reasonText(c.Reason, c.Address)+"\n\nПопробуйте другой логин.", nil)
		return
	}
	b.say(ctx, chat, fmt.Sprintf("Адрес <code>%s</code> свободен.", html.EscapeString(c.Address)),
		&keyboard{Rows: [][]button{
			{{Text: "Создать " + c.Address, Data: cbCreate + c.Login}},
			{{Text: "Другой логин", Data: cbOtherLogin}},
		}})
}

func reasonText(reason, address string) string {
	switch reason {
	case "taken":
		return fmt.Sprintf("Адрес <code>%s</code> уже занят.", html.EscapeString(address))
	case "reserved":
		return "Этот логин зарезервирован: служебные имена и названия организаций не выдаются."
	default:
		return "Так логин не получится: 3–32 символа, латинские буквы, цифры, точка, дефис или подчёркивание; начинается с буквы."
	}
}

func (b *bot) create(ctx context.Context, chat int64, from tgUser, login string) {
	a, err := b.api.createAccount(ctx, from.ID, login, from.LanguageCode)
	switch code := errCode(err); {
	case err == nil:
		b.setAwaiting(from.ID, false)
		b.sendCredentials(ctx, chat, a, "Готово! Почта создана.")
		// The menu right away: paid features, new password, settings.
		b.showAccount(ctx, chat, a)
	case code == "registered":
		b.setAwaiting(from.ID, false)
		b.say(ctx, chat, "У вас уже есть адрес — бесплатно выдаётся один на аккаунт Telegram.", nil)
		b.start(ctx, chat, from)
	case code == "taken", code == "reserved", code == "invalid":
		b.setAwaiting(from.ID, true)
		b.say(ctx, chat, reasonText(code, login+"@lunlun.email")+"\n\nПопробуйте другой логин.", nil)
	case code == "banned":
		b.say(ctx, chat, bannedText, nil)
	case code == "busy":
		b.setAwaiting(from.ID, true)
		b.say(ctx, chat, "Сейчас слишком много регистраций. Попробуйте через час — логин можно будет выбрать тот же, если его не займут.", nil)
	default:
		b.fail(ctx, chat, err)
	}
}

func (b *bot) askPassword(ctx context.Context, chat int64, from tgUser) {
	b.say(ctx, chat, "Выдать новый пароль? Старый сразу перестанет работать — почтовые программы попросят ввести новый.",
		&keyboard{Rows: [][]button{{{Text: "Да, новый пароль", Data: cbPasswordOK}}}})
}

func (b *bot) resetPassword(ctx context.Context, chat int64, from tgUser) {
	a, err := b.api.resetPassword(ctx, from.ID)
	switch errCode(err) {
	case "":
		if err != nil {
			b.fail(ctx, chat, err)
			return
		}
		b.sendCredentials(ctx, chat, a, "Новый пароль готов.")
	case "not_found":
		b.start(ctx, chat, from)
	case "banned":
		b.say(ctx, chat, bannedText, nil)
	default:
		b.fail(ctx, chat, err)
	}
}

// sendCredentials shows the password once and deletes the message after
// credsTTL, so it does not stay in the chat history.
func (b *bot) sendCredentials(ctx context.Context, chat int64, a *account, title string) {
	text := fmt.Sprintf("%s\n\nАдрес: <code>%s</code>\nПароль: <tg-spoiler><code>%s</code></tg-spoiler>\n\n"+
		"Сохраните пароль: это сообщение удалится через %d минут. Забудете — получите новый здесь же, командой /password.\n\n%s",
		title, html.EscapeString(a.Address), html.EscapeString(a.Password), int(b.cfg.credsTTL.Minutes()), b.settingsText(a.Address))
	id, err := b.tg.send(ctx, chat, text, nil)
	if err != nil {
		log.Printf("send credentials: %v", err)
		return
	}
	b.del.add(chat, id, time.Now().Add(b.cfg.credsTTL))
}

func (b *bot) settingsText(address string) string {
	login := "ваш адрес целиком"
	if address != "" {
		login = "<code>" + html.EscapeString(address) + "</code>"
	}
	h := html.EscapeString(b.cfg.mailHost)
	return fmt.Sprintf("<b>Приложение DDMail</b> — введите адрес и пароль, остальное оно настроит само: %s/apps.html\n\n"+
		"<b>Другие программы</b> (Thunderbird, Outlook, «Почта»):\n"+
		"Входящая (IMAP): <code>%s</code>, порт 993, SSL/TLS\n"+
		"Исходящая (SMTP): <code>%s</code>, порт 465, SSL/TLS\n"+
		"Логин: %s", b.cfg.siteURL, h, h, login)
}

func (b *bot) helpText() string {
	return "/start — ваш адрес или регистрация\n/password — новый пароль\n/settings — настройки почтовых программ\n" +
		"/balance — баланс и платные возможности\n/lists — мои подписки на рассылки\n/refund — вернуть неизрасходованные звёзды\n/paysupport — вопросы по оплате\n\n" +
		"Сайт сервиса: " + b.cfg.siteURL
}

func (b *bot) say(ctx context.Context, chat int64, text string, kb *keyboard) {
	if _, err := b.tg.send(ctx, chat, text, kb); err != nil {
		log.Printf("send to %d: %v", chat, err)
	}
}

func (b *bot) fail(ctx context.Context, chat int64, err error) {
	log.Printf("chat %d: %v", chat, err)
	b.say(ctx, chat, "Что-то пошло не так на нашей стороне. Попробуйте через пару минут.", nil)
}
