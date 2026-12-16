package web

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ddletotam/ddmailserver/internal/avatar"
	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/gorilla/mux"
)

// The staff directory (docs/corporate-plan.md, stage 2).

// person makes a server user whose own mailbox is local@domain.
func (e *orgEnv) person(local string, d *models.Domain) (*models.User, *models.Mailbox) {
	e.t.Helper()
	u, err := e.db.CreateUser(e.tag+"-"+local, "x", "", "")
	if err != nil {
		e.t.Fatal(err)
	}
	m := &models.Mailbox{UserID: u.ID, DomainID: d.ID, LocalPart: local, Enabled: true}
	if err := e.db.CreateMailbox(m); err != nil {
		e.t.Fatal(err)
	}
	return u, m
}

func vars(org, id int64) map[string]string {
	return map[string]string{"org": fmt.Sprint(org), "id": fmt.Sprint(id)}
}

func (e *orgEnv) upload(u *models.User, h http.HandlerFunc, v map[string]string, data []byte) int {
	e.t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	p, _ := mw.CreateFormFile("photo", "p.jpg")
	_, _ = p.Write(data)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/x", &b)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	h(w, mux.SetURLVars(withUser(r, u), v))
	return w.Code
}

func testPNG(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

func TestStaffCards(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	ivan, ivanBox := e.person("ivan", e.domA)
	_, annaBox := e.person("anna", e.domA)
	_, bobBox := e.person("bob", e.domB)
	annaAddr := "anna@" + e.domA.Domain

	save := func(u *models.User, id int64, form url.Values) int {
		code, _ := e.call(u, s.HandleAdminSaveStaffCard, "POST", form, vars(e.orgA.ID, id))
		return code
	}
	form := url.Values{"type": {"person"}, "full_name": {"Иванов, Иван"}, "job_title": {"Инженер"}, "department": {"Разработка"},
		"mobile": {"+7 900"}, "manager": {strings.ToUpper(annaAddr)}, "floor": {"7"}}
	if code := save(e.adminA, ivanBox.ID, form); code != http.StatusOK {
		t.Fatalf("save: %d", code)
	}
	c, err := e.db.GetStaffCard(e.orgA.ID, ivanBox.ID)
	if err != nil || c.FullName != "Иванов, Иван" || c.ManagerID != annaBox.ID || c.ManagerAddress != annaAddr || c.Floor != "" || c.Managed {
		t.Fatalf("card: %+v %v", c, err)
	}

	// Чужая организация: ни правка, ни чужой ящик в своей, ни чужой руководитель.
	if code := save(e.adminB, ivanBox.ID, form); code != http.StatusNotFound {
		t.Errorf("other org's admin saves: %d", code)
	}
	if code := save(e.adminA, bobBox.ID, form); code != http.StatusNotFound {
		t.Errorf("other org's mailbox through own org: %d", code)
	}
	form.Set("manager", "bob@"+e.domB.Domain)
	if code := save(e.adminA, ivanBox.ID, form); code != http.StatusBadRequest {
		t.Errorf("manager from another org: %d", code)
	}
	if code := save(e.adminA, ivanBox.ID, url.Values{"type": {"room"}}); code != http.StatusBadRequest {
		t.Errorf("a person's mailbox became a room: %d", code)
	}

	// Список: поиск и фильтры; чужих нет.
	page := func(u *models.User, q string) (int, string) {
		w := httptest.NewRecorder()
		s.HandleAdminStaffPage(w, mux.SetURLVars(withUser(httptest.NewRequest("GET", "/x?"+q, nil), u), vars(e.orgA.ID, 0)))
		return w.Code, w.Body.String()
	}
	code, body := page(e.adminA, "")
	if code != http.StatusOK || !strings.Contains(body, "Иванов, Иван") || !strings.Contains(body, annaAddr) || strings.Contains(body, e.domB.Domain) {
		t.Errorf("staff page: %d", code)
	}
	if _, body = page(e.adminA, "q="+url.QueryEscape("иван инженер")); !strings.Contains(body, "Показано 1 из 2") {
		t.Error("search did not narrow the list to one")
	}
	if _, body = page(e.adminA, "type=room"); !strings.Contains(body, "Показано 0 из 2") {
		t.Error("type filter")
	}
	if code, _ = page(e.adminB, ""); code != http.StatusNotFound {
		t.Errorf("other org's staff page: %d", code)
	}
	for _, mb := range []int64{ivanBox.ID, annaBox.ID} {
		w := httptest.NewRecorder()
		s.HandleAdminStaffCardPage(w, mux.SetURLVars(withUser(httptest.NewRequest("GET", "/x", nil), e.adminA), vars(e.orgA.ID, mb)))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "card-form") || !strings.Contains(w.Body.String(), "</script>\n") {
			t.Errorf("card page: %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	s.HandleSettingsPage(w, withUser(httptest.NewRequest("GET", "/settings", nil), ivan))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Моя карточка") || !strings.Contains(w.Body.String(), "коллеги не видят") {
		t.Errorf("own card on settings: %d", w.Code)
	}

	// Имя отправителя: из карточки, если своего нет.
	ivanAddr := "ivan@" + e.domA.Domain
	for from, want := range map[string]string{
		ivanAddr:                  "Иванов Иван <" + ivanAddr + ">",
		"<" + ivanAddr + ">":      "Иванов Иван <" + ivanAddr + ">",
		"Ваня <" + ivanAddr + ">": "Ваня <" + ivanAddr + ">",
		annaAddr:                  annaAddr, // не его ящик
		"x@gmail.com":             "x@gmail.com",
	} {
		if got := s.withStaffName(ivan.ID, from); got != want {
			t.Errorf("withStaffName(%q) = %q, want %q", from, got, want)
		}
	}
}

func TestStaffResources(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	org := vars(e.orgA.ID, 0)
	form := url.Values{"type": {"room"}, "full_name": {"Байкал"}, "local_part": {"baikal"}, "domain_id": {fmt.Sprint(e.domA.ID)},
		"capacity": {"8"}, "floor": {"3"}, "job_title": {"нет"}}
	code, body := e.call(e.adminA, s.HandleAdminCreateResource, "POST", form, org)
	if code != http.StatusCreated {
		t.Fatalf("create room: %d %v", code, body)
	}
	c, err := e.db.GetStaffCard(e.orgA.ID, int64(body["id"].(float64)))
	if err != nil || c.Type != db.MailboxRoom || c.Capacity != 8 || c.Floor != "3" || c.JobTitle != "" || c.UserID != 0 {
		t.Fatalf("room: %+v %v", c, err)
	}
	for _, pw := range []string{"!", "", "x"} {
		if _, err := e.db.AuthenticateProtocol(c.Address, pw); err == nil {
			t.Errorf("signed in to a room with %q", pw)
		}
	}
	if code, _ = e.call(e.adminA, s.HandleAdminCreateResource, "POST", form, org); code != http.StatusConflict {
		t.Errorf("same address twice: %d", code)
	}
	bad := url.Values{"type": {"room"}, "full_name": {"X"}, "local_part": {"x"}, "domain_id": {fmt.Sprint(e.domB.ID)}}
	if code, _ = e.call(e.adminA, s.HandleAdminCreateResource, "POST", bad, org); code == http.StatusCreated {
		t.Error("room on another organization's domain")
	}
	if code, _ = e.call(e.server, s.HandleAdminCreateResource, "POST", bad, org); code != http.StatusBadRequest {
		t.Errorf("server admin, domain of another org: %d", code)
	}
	bad.Set("type", "person")
	if code, _ = e.call(e.adminA, s.HandleAdminCreateResource, "POST", bad, org); code != http.StatusBadRequest {
		t.Errorf("person as a resource: %d", code)
	}
	if code, _ = e.call(e.adminB, s.HandleAdminSetShowMobile, "POST", url.Values{"show": {"1"}}, org); code != http.StatusNotFound {
		t.Errorf("other org's admin opens mobiles: %d", code)
	}
	if v, err := e.db.OrgShowsMobile(e.orgA.ID); err != nil || v {
		t.Errorf("mobile shown by default: %v %v", v, err)
	}
	if code, _ = e.call(e.adminA, s.HandleAdminSetShowMobile, "POST", url.Values{"show": {"1"}}, org); code != http.StatusOK {
		t.Errorf("show mobile: %d", code)
	}
	if v, _ := e.db.OrgShowsMobile(e.orgA.ID); !v {
		t.Error("mobile setting not saved")
	}
}

// Фото видят только коллеги; заблокированного не видят и они. Адреса
// организации наружу (Gravatar, Libravatar) не уходят.
func TestStaffPhotos(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	ivan, ivanBox := e.person("ivan", e.domA)
	anna, _ := e.person("anna", e.domA)
	bob, _ := e.person("bob", e.domB)
	addr := "ivan@" + e.domA.Domain
	own := map[string]string{"id": fmt.Sprint(ivanBox.ID)}

	if code := e.upload(ivan, s.HandleSetOwnStaffPhoto, own, testPNG(64, 64)); code != http.StatusOK {
		t.Fatalf("own photo: %d", code)
	}
	if code := e.upload(anna, s.HandleSetOwnStaffPhoto, own, testPNG(64, 64)); code != http.StatusNotFound {
		t.Errorf("colleague changes ivan's photo: %d", code)
	}
	for name, data := range map[string][]byte{"text": []byte("<svg onload=x>"), "huge": testPNG(maxPhotoSide+1, 1)} {
		if code := e.upload(ivan, s.HandleSetOwnStaffPhoto, own, data); code != http.StatusBadRequest {
			t.Errorf("%s accepted: %d", name, code)
		}
	}
	data, mime, err := e.db.GetStaffPhoto(ivanBox.ID)
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("stored photo: %q %v", mime, err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Errorf("stored photo is not a JPEG: %v", err)
	}

	// Прежняя запись общего кэша не всплывает, а «нет картинки» в нём избавляет
	// тест от похода в сеть.
	if err := e.db.PutAvatar(addr, "none", nil, "", 3600_000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.db.Exec(`DELETE FROM avatar_cache WHERE email = $1`, addr) })
	sees := func(u *models.User) string {
		t.Helper()
		r, err := avatar.New(e.db).Get(context.Background(), u.ID, addr)
		if err != nil {
			t.Fatal(err)
		}
		return r.Source
	}
	if got := sees(anna); got != "staff" {
		t.Errorf("colleague sees %q", got)
	}
	if got := sees(bob); got != "none" {
		t.Errorf("another organization sees %q", got)
	}
	if entry, err := e.db.GetAvatar(addr); err != nil || entry == nil || len(entry.Data) != 0 {
		t.Errorf("staff photo got into the shared cache: %+v %v", entry, err)
	}
	if _, err := e.db.Exec(`UPDATE users SET is_banned = true WHERE id = $1`, ivan.ID); err != nil {
		t.Fatal(err)
	}
	if got := sees(anna); got != "none" {
		t.Errorf("blocked person's photo: %q", got)
	}
}

// Общий кэш читается, а фото из чужой адресной книги, попавшее в него раньше,
// не отдаётся.
func TestAvatarCache(t *testing.T) {
	e := newOrgEnv(t)
	addr := "someone@" + e.tag + ".invalid"
	t.Cleanup(func() { _, _ = e.db.Exec(`DELETE FROM avatar_cache WHERE email = $1`, addr) })
	get := func() *avatar.Result {
		t.Helper()
		r, err := avatar.New(e.db).Get(context.Background(), 0, addr)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := e.db.PutAvatar(addr, "gravatar", []byte("pic"), "image/png", 3600_000); err != nil {
		t.Fatal(err)
	}
	if r := get(); r.Source != "gravatar" || string(r.Data) != "pic" {
		t.Errorf("cached picture not used: %+v", r)
	}
	// Просмотр отменён заранее: за картинкой в сеть не пойдёт.
	if err := e.db.PutAvatar(addr, "carddav", []byte("private"), "image/png", 3600_000); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r, err := avatar.New(e.db).Get(ctx, 0, addr); err != nil || len(r.Data) != 0 {
		t.Errorf("somebody's contact photo served from the shared cache: %+v %v", r, err)
	}
}
