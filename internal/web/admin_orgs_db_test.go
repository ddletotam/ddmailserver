package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/clientip"
	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/migrations"
	"github.com/gorilla/mux"
	_ "github.com/lib/pq"
)

// Organizations against a real database (MAILSERVER_TEST_DSN): an
// organization administrator manages their organization and nothing else
// (docs/corporate-plan.md, stage 1.1).

type orgEnv struct {
	t      *testing.T
	db     *db.DB
	srv    *Server
	tag    string
	server *models.User // server administrator
	orgA   *models.Organization
	orgB   *models.Organization
	adminA *models.User
	adminB *models.User
	domA   *models.Domain
	domB   *models.Domain
	txt    map[string][]string // fake DNS TXT
}

func newOrgEnv(t *testing.T) *orgEnv {
	t.Helper()
	dsn := os.Getenv("MAILSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("set MAILSERVER_TEST_DSN to a Postgres DSN to run DB integration tests")
	}
	raw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	database := &db.DB{DB: raw}
	database.SetEncryptionKey("org-test-key")
	if err := database.RunMigrations(context.Background(), migrations.FS()); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	resolver, err := clientip.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	i18n := NewI18nManager()
	e := &orgEnv{t: t, db: database, tag: fmt.Sprintf("zzorg%d", time.Now().UnixNano()), txt: map[string][]string{}}
	e.srv = &Server{database: database, clientIP: resolver, i18nManager: i18n, i18n: i18n.Get("ru")}
	e.srv.lookupTXT = func(_ context.Context, name string) ([]string, error) { return e.txt[name], nil }

	e.server, err = database.CreateAdmin(e.tag+"-srv", "x")
	if err != nil {
		t.Fatal(err)
	}
	if e.orgA, err = database.CreateOrganization(e.tag + " A"); err != nil {
		t.Fatal(err)
	}
	if e.orgB, err = database.CreateOrganization(e.tag + " B"); err != nil {
		t.Fatal(err)
	}
	if e.adminA, err = database.CreateOrgAdmin(e.tag+"-a", "x", e.orgA.ID); err != nil {
		t.Fatal(err)
	}
	if e.adminB, err = database.CreateOrgAdmin(e.tag+"-b", "x", e.orgB.ID); err != nil {
		t.Fatal(err)
	}
	e.domA = e.serverDomain("a", e.orgA.ID)
	e.domB = e.serverDomain("b", e.orgB.ID)

	t.Cleanup(func() {
		like := e.tag + "%"
		for _, q := range []string{
			`DELETE FROM users WHERE kind = 'mailbox' AND username LIKE '%` + e.tag + `%'`,
			`DELETE FROM domains WHERE domain LIKE $1`,
			`DELETE FROM users WHERE username LIKE $1`,
			`DELETE FROM organizations WHERE name LIKE $1`,
			`DELETE FROM admin_audit_log WHERE admin_name LIKE $1`,
		} {
			args := []any{like}
			if !strings.Contains(q, "$1") {
				args = nil
			}
			if _, err := raw.Exec(q, args...); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	})
	return e
}

func (e *orgEnv) serverDomain(label string, orgID int64) *models.Domain {
	d := &models.Domain{Domain: e.tag + label + ".test", UserID: e.server.ID, Enabled: true, Verified: true, OrganizationID: orgID}
	if err := e.db.CreateDomain(d); err != nil {
		e.t.Fatal(err)
	}
	return d
}

// call runs handler h as user u with form values and route vars.
func (e *orgEnv) call(u *models.User, h http.HandlerFunc, method string, form url.Values, vars map[string]string) (int, map[string]any) {
	e.t.Helper()
	r := httptest.NewRequest(method, "/api/admin/x", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r = mux.SetURLVars(withUser(r, u), vars)
	w := httptest.NewRecorder()
	h(w, r)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func id(v int64) map[string]string { return map[string]string{"id": fmt.Sprint(v)} }

func TestOrgAdminSeesOnlyOwnOrganization(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv

	// Чужой домен — как несуществующий.
	if code, _ := e.call(e.adminA, s.HandleAdminToggleDomain, "POST", nil, id(e.domB.ID)); code != http.StatusNotFound {
		t.Errorf("toggle other org's domain: %d, want 404", code)
	}
	if code, _ := e.call(e.adminA, s.HandleAdminDeleteDomain, "DELETE", nil, id(e.domB.ID)); code != http.StatusNotFound {
		t.Errorf("delete other org's domain: %d, want 404", code)
	}
	if code, _ := e.call(e.adminA, s.HandleAdminCreateMailbox, "POST",
		url.Values{"domain_id": {fmt.Sprint(e.domB.ID)}, "local_part": {"ivan"}}, nil); code != http.StatusNotFound {
		t.Errorf("mailbox on other org's domain: %d, want 404", code)
	}

	// Свой — можно; ящик со своей учёткой и паролем.
	code, body := e.call(e.adminA, s.HandleAdminCreateMailbox, "POST",
		url.Values{"domain_id": {fmt.Sprint(e.domA.ID)}, "local_part": {"ivan"}}, nil)
	if code != http.StatusCreated || body["password"] == "" {
		t.Fatalf("mailbox on own domain: %d %v", code, body)
	}
	mbs, err := e.db.GetMailboxesByDomainID(e.domA.ID)
	if err != nil || len(mbs) != 1 {
		t.Fatalf("mailboxes of A: %v %v", mbs, err)
	}
	// Админ B не трогает ящик A.
	for _, h := range []http.HandlerFunc{s.HandleAdminMailboxPassword, s.HandleAdminToggleMailbox, s.HandleAdminDeleteMailbox} {
		if code, _ := e.call(e.adminB, h, "POST", nil, id(mbs[0].ID)); code != http.StatusNotFound {
			t.Errorf("org B admin on A's mailbox: %d, want 404", code)
		}
	}
	// Выдать адрес пользователю сервера может только админ сервера.
	if code, _ := e.call(e.adminA, s.HandleAdminCreateMailbox, "POST",
		url.Values{"domain_id": {fmt.Sprint(e.domA.ID)}, "local_part": {"petr"}, "owner": {e.server.Username}}, nil); code != http.StatusForbidden {
		t.Errorf("org admin, mailbox for a user: %d, want 403", code)
	}

	// Администраторы: только своей организации.
	if code, _ := e.call(e.adminA, s.HandleAdminCreateOrgAdmin, "POST",
		url.Values{"username": {e.tag + "-a2"}}, map[string]string{"org": fmt.Sprint(e.orgB.ID)}); code != http.StatusNotFound {
		t.Errorf("admin into other org: %d, want 404", code)
	}
	code, body = e.call(e.adminA, s.HandleAdminCreateOrgAdmin, "POST",
		url.Values{"username": {e.tag + "-a2"}}, map[string]string{"org": fmt.Sprint(e.orgA.ID)})
	if code != http.StatusCreated || body["password"] == "" {
		t.Fatalf("admin into own org: %d %v", code, body)
	}
	if code, _ := e.call(e.adminA, s.HandleAdminDeleteOrgAdmin, "DELETE", nil,
		map[string]string{"org": fmt.Sprint(e.orgB.ID), "id": fmt.Sprint(e.adminB.ID)}); code != http.StatusNotFound {
		t.Errorf("delete other org's admin: %d, want 404", code)
	}
	if code, _ := e.call(e.adminA, s.HandleAdminDeleteOrgAdmin, "DELETE", nil,
		map[string]string{"org": fmt.Sprint(e.orgA.ID), "id": fmt.Sprint(e.adminA.ID)}); code != http.StatusBadRequest {
		t.Errorf("delete yourself: %d, want 400", code)
	}

	// Серверное — нельзя.
	for name, h := range map[string]http.HandlerFunc{
		"create org": s.HandleAdminCreateOrganization, "delete user": s.HandleAdminDeleteUser,
		"create admin": s.HandleAdminCreateAdmin, "move domain": s.HandleAdminSetDomainOrganization,
	} {
		if code, _ := e.call(e.adminA, s.serverAdminOnly(h), "POST", nil, id(1)); code != http.StatusForbidden {
			t.Errorf("%s by org admin: %d, want 403", name, code)
		}
	}
	if adminMayCallAPIAs(e.adminA, "/api/settings/oauth/google") {
		t.Error("org admin may change the server's OAuth settings")
	}

	// Журнал: у A — только про A.
	actions, err := e.db.ListAdminActions(100, e.orgA.ID)
	if err != nil || len(actions) == 0 {
		t.Fatalf("audit of A: %v %v", actions, err)
	}
	for _, a := range actions {
		if a.OrganizationID != e.orgA.ID {
			t.Errorf("audit of A has an entry of org %d: %+v", a.OrganizationID, a)
		}
	}
}

func TestOrgAdminDomainNeedsDNS(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	name := e.tag + "new.test"

	code, body := e.call(e.adminA, s.HandleAdminCreateDomain, "POST", url.Values{"domain": {name}}, nil)
	if code != http.StatusCreated || body["verified"] != false {
		t.Fatalf("org admin adds a domain: %d %v", code, body)
	}
	domID := int64(body["id"].(float64))
	d, err := e.db.GetDomainByID(domID)
	if err != nil || d.OrganizationID != e.orgA.ID || d.Verified {
		t.Fatalf("new domain: %+v %v", d, err)
	}
	// Неподтверждённый домен не локальный, и ящики на нём не заводятся.
	if _, err := e.db.GetDomainByName(name); err == nil {
		t.Error("unverified domain is local")
	}
	if code, _ := e.call(e.adminA, s.HandleAdminCreateMailbox, "POST",
		url.Values{"domain_id": {fmt.Sprint(domID)}, "local_part": {"ivan"}}, nil); code != http.StatusBadRequest {
		t.Errorf("mailbox on unverified domain: %d, want 400", code)
	}
	// Без записи — не подтверждается; с записью — подтверждает и другой админ
	// той же организации, но не чужой.
	if code, _ := e.call(e.adminA, s.HandleAdminVerifyDomain, "POST", nil, id(domID)); code != http.StatusConflict {
		t.Errorf("verify without TXT: %d, want 409", code)
	}
	e.txt[name] = []string{domainVerifyPrefix + d.VerifyToken}
	if code, _ := e.call(e.adminB, s.HandleAdminVerifyDomain, "POST", nil, id(domID)); code != http.StatusNotFound {
		t.Errorf("verify by other org: %d, want 404", code)
	}
	a2, err := e.db.CreateOrgAdmin(e.tag+"-a3", "x", e.orgA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.call(a2, s.HandleAdminVerifyDomain, "POST", nil, id(domID)); code != http.StatusOK {
		t.Fatalf("verify by a colleague: %d", code)
	}
	if _, err := e.db.GetDomainByName(name); err != nil {
		t.Errorf("verified domain is not local: %v", err)
	}

	// Подтверждённый чужой домен не забрать.
	if code, _ := e.call(e.adminA, s.HandleAdminCreateDomain, "POST", url.Values{"domain": {e.domB.Domain}}, nil); code != http.StatusConflict {
		t.Errorf("claim a verified domain: %d, want 409", code)
	}

	// Удалённый админ, добавивший домен, не уносит его с собой.
	if code, _ := e.call(a2, s.HandleAdminDeleteOrgAdmin, "DELETE", nil,
		map[string]string{"org": fmt.Sprint(e.orgA.ID), "id": fmt.Sprint(e.adminA.ID)}); code != http.StatusOK {
		t.Fatalf("delete org admin: %d", code)
	}
	if d, err := e.db.GetDomainByID(domID); err != nil || d.UserID != a2.ID {
		t.Fatalf("domain after its admin is deleted: %+v %v", d, err)
	}
}

func TestDeleteOrganization(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	org := map[string]string{"org": fmt.Sprint(e.orgA.ID)}

	if code, _ := e.call(e.server, s.HandleAdminDeleteOrganization, "DELETE", nil, org); code != http.StatusConflict {
		t.Fatalf("delete org with domains: %d, want 409", code)
	}
	// Домен, который завёл админ организации, при выводе из неё переходит
	// админу сервера — иначе удаление админа организации удалило бы домен.
	d := &models.Domain{Domain: e.tag + "own.test", UserID: e.adminA.ID, Enabled: true, Verified: true, OrganizationID: e.orgA.ID}
	if err := e.db.CreateDomain(d); err != nil {
		t.Fatal(err)
	}
	for _, dom := range []*models.Domain{e.domA, d} {
		if code, _ := e.call(e.server, s.HandleAdminSetDomainOrganization, "POST",
			url.Values{"organization_id": {"0"}}, id(dom.ID)); code != http.StatusOK {
			t.Fatalf("move domain out: %d", code)
		}
	}
	if got, _ := e.db.GetDomainByID(d.ID); got == nil || got.OrganizationID != 0 || got.UserID != e.server.ID {
		t.Fatalf("domain moved out: %+v", got)
	}
	if code, _ := e.call(e.server, s.HandleAdminDeleteOrganization, "DELETE", nil, org); code != http.StatusOK {
		t.Fatalf("delete empty org: %d", code)
	}
	if _, err := e.db.GetUserByID(e.adminA.ID); err == nil {
		t.Error("org admin survived their organization")
	}
	if _, err := e.db.GetDomainByID(d.ID); err != nil {
		t.Errorf("domain lost with the organization: %v", err)
	}

	// Название — без учёта регистра.
	if _, err := e.db.CreateOrganization(strings.ToUpper(e.orgB.Name)); err != db.ErrOrgNameTaken {
		t.Errorf("duplicate name: %v", err)
	}
}

// Страницы рендерятся для обеих ролей, и админ организации видит только своё.
func TestAdminPagesRender(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	render := func(u *models.User, h http.HandlerFunc) (int, string) {
		w := httptest.NewRecorder()
		h(w, withUser(httptest.NewRequest("GET", "/admin/domains", nil), u))
		return w.Code, w.Body.String()
	}
	code, body := render(e.adminA, s.HandleAdminDomainsPage)
	if code != http.StatusOK || !strings.Contains(body, e.domA.Domain) || strings.Contains(body, e.domB.Domain) {
		t.Errorf("org A domains page: %d, has A=%v, has B=%v", code, strings.Contains(body, e.domA.Domain), strings.Contains(body, e.domB.Domain))
	}
	code, body = render(e.server, s.HandleAdminDomainsPage)
	if code != http.StatusOK || !strings.Contains(body, e.domA.Domain) || !strings.Contains(body, e.domB.Domain) {
		t.Errorf("server domains page: %d", code)
	}
	code, body = render(e.server, s.HandleAdminOrganizationsPage)
	if code != http.StatusOK || !strings.Contains(body, e.orgA.Name) || !strings.Contains(body, e.adminA.Username) {
		t.Errorf("organizations page: %d", code)
	}
	w := httptest.NewRecorder()
	s.HandleAdminPage(w, withUser(httptest.NewRequest("GET", "/admin", nil), e.adminA))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin/domains" {
		t.Errorf("org admin on /admin: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// Страница каталога: своя организация — да, чужая — нет; пароль служебной
// учётки на страницу не попадает, пустое поле при сохранении его не стирает.
func TestDirectoryPage(t *testing.T) {
	e := newOrgEnv(t)
	s := e.srv
	org := map[string]string{"org": fmt.Sprint(e.orgA.ID)}
	form := url.Values{"kind": {"ad"}, "urls": {"ldaps://dc1.example.com"}, "bind_dn": {"CN=svc"},
		"bind_password": {"Secret-Bind-Pw"}, "base_dn": {"DC=example,DC=com"}, "user_filter": {"(mail=*)"},
		"lockout_threshold": {"5"}, "lockout_window_minutes": {"30"}, "sync_interval_minutes": {"15"}, "enabled": {"on"}}
	if code, body := e.call(e.adminA, s.HandleAdminSaveDirectory, "POST", form, org); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, body)
	}
	form.Set("bind_password", "")
	if code, _ := e.call(e.adminA, s.HandleAdminSaveDirectory, "POST", form, org); code != http.StatusOK {
		t.Fatalf("save again: %d", code)
	}
	if d, err := e.db.GetOrgDirectory(e.orgA.ID); err != nil || d.BindPassword != "Secret-Bind-Pw" {
		t.Fatalf("stored password: %v %v", d, err)
	}
	form.Set("urls", "ldap://dc1.example.com")
	if code, _ := e.call(e.adminA, s.HandleAdminSaveDirectory, "POST", form, org); code != http.StatusBadRequest {
		t.Errorf("plain ldap saved: %d", code)
	}
	if code, _ := e.call(e.adminB, s.HandleAdminSaveDirectory, "POST", form, org); code != http.StatusNotFound {
		t.Errorf("other org's admin saves: %d", code)
	}

	r := mux.SetURLVars(withUser(httptest.NewRequest("GET", "/admin/organizations/x/directory", nil), e.adminA), org)
	w := httptest.NewRecorder()
	s.HandleAdminDirectoryPage(w, r)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Secret-Bind-Pw") || !strings.Contains(w.Body.String(), "ldaps://dc1.example.com") {
		t.Errorf("directory page: %d, leaks password=%v", w.Code, strings.Contains(w.Body.String(), "Secret-Bind-Pw"))
	}
	r = mux.SetURLVars(withUser(httptest.NewRequest("GET", "/admin/organizations/x/directory", nil), e.adminB), org)
	w = httptest.NewRecorder()
	s.HandleAdminDirectoryPage(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("other org's directory page: %d", w.Code)
	}
}
