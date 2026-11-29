package worker

import (
	"testing"

	"github.com/ddletotam/ddmailserver/internal/parser"
)

func outgoingVerdict(t *testing.T, raw string) bool {
	t.Helper()
	p, err := parser.New().ParseBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	spam := outgoingIsSpam(parser.NewAnalyzer(nil), p)
	t.Logf("score %.1f %v", p.SpamScore, p.SpamReasons)
	return spam
}

func TestOutgoingSpamCheck(t *testing.T) {
	ordinary := "From: vasya@lunlun.email\r\nTo: petya@example.com\r\nSubject: =?utf-8?b?0J3QsCDQstGL0YXQvtC00L3Ri9C1?=\r\nMessage-ID: <a@b>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nПривет! Встречаемся в субботу у Пети, адрес пришлю ссылкой: https://yandex.ru/maps/-/abc\r\n"
	if outgoingVerdict(t, ordinary) {
		t.Fatal("an ordinary letter held as spam")
	}
	business := "From: shop@lunlun.email\r\nTo: client@example.com\r\nSubject: Order\r\nMessage-ID: <e@f>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nЗдравствуйте! Ваш заказ собран. На следующую покупку действует скидка 10%, " +
		"а бонусы начислены на карту. Доставка завтра с 10 до 14.\r\n"
	if outgoingVerdict(t, business) {
		t.Fatal("a business letter held as spam")
	}
	spam := "From: vasya@lunlun.email\r\nTo: petya@example.com\r\nSubject: =?utf-8?b?0JLQq9CY0JPQoNCr0Kgg0JrQkNCX0JjQndCeINCR0J7QndCj0KEh?=\r\nMessage-ID: <c@d>\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n<p>Казино! Бонус на баланс, ставки, криптовалюта, приветственный бонус, закрытый клуб VIP, " +
		"заработок без вложений, работа на дому: <a href=\"https://bit.ly/x\">жми</a> <a href=\"https://cutt.ly/y\">тут</a></p>\r\n"
	if !outgoingVerdict(t, spam) {
		t.Fatal("obvious spam not held")
	}
}
