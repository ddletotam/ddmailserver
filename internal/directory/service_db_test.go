package directory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/migrations"
	_ "github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
)

// The service against a real database (MAILSERVER_TEST_DSN) and a fake
// directory: what synchronization does to staff, and how staff sign in.

type fakeDir struct {
	mu          sync.Mutex
	entries     []Entry
	searchErr   error
	passwords   map[string]string // guid → password
	unavailable bool
	authCalls   int
}

func (f *fakeDir) search(context.Context, *Config) ([]Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Entry(nil), f.entries...), f.searchErr
}

func (f *fakeDir) authenticate(_ context.Context, _ *Config, guid, password string) (*Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCalls++
	if f.unavailable {
		return nil, ErrUnavailable
	}
	for i := range f.entries {
		e := f.entries[i]
		if e.GUID != guid {
			continue
		}
		if e.Disabled {
			return &e, ErrBadCredentials
		}
		if f.passwords[guid] != password {
			return &e, ErrBadCredentials
		}
		return &e, nil
	}
	return nil, ErrBadCredentials
}

type dirEnv struct {
	t       *testing.T
	db      *db.DB
	svc     *Service
	dir     *fakeDir
	org     *models.Organization
	tag     string
	d1, d2  string // the organization's domains
	other   string // a domain of no organization
	revoked []int64
}

func newDirEnv(t *testing.T) *dirEnv {
	t.Helper()
	dsn := os.Getenv("MAILSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("set MAILSERVER_TEST_DSN to a Postgres DSN to run DB integration tests")
	}
	raw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	database := &db.DB{DB: raw}
	database.SetEncryptionKey("directory-test-key")
	if err := database.RunMigrations(context.Background(), migrations.FS()); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	e := &dirEnv{t: t, db: database, tag: fmt.Sprintf("zzdir%d", time.Now().UnixNano()),
		dir: &fakeDir{passwords: map[string]string{}}}
	e.d1, e.d2, e.other = e.tag+"one.test", e.tag+"two.test", e.tag+"other.test"
	if e.org, err = database.CreateOrganization(e.tag); err != nil {
		t.Fatal(err)
	}
	owner, err := database.CreateAdmin(e.tag+"-srv", "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		name string
		org  int64
	}{{e.d1, e.org.ID}, {e.d2, e.org.ID}, {e.other, 0}} {
		if err := database.CreateDomain(&models.Domain{Domain: d.name, UserID: owner.ID, Enabled: true, Verified: true, OrganizationID: d.org}); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.SaveOrgDirectory(&db.OrgDirectory{OrgID: e.org.ID, Kind: KindAD, URLs: "ldaps://dc.invalid",
		BindDN: "CN=svc", BindPassword: "p", BaseDN: "DC=x", UserFilter: "(mail=*)", LockoutThreshold: 5,
		LockoutWindowMinutes: 30, SyncIntervalMinutes: 15, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	e.svc = New(database, func(id int64) { e.revoked = append(e.revoked, id) })
	e.svc.search, e.svc.authenticate = e.dir.search, e.dir.authenticate
	database.SetDirectoryPasswordCheck(e.svc.CheckPassword)

	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM users WHERE dir_org_id = $1`,
			`DELETE FROM domains WHERE organization_id = $1`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := raw.Exec(q, e.org.ID); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
		like := e.tag + "%"
		for _, q := range []string{`DELETE FROM domains WHERE domain LIKE $1`, `DELETE FROM users WHERE username LIKE $1`} {
			if _, err := raw.Exec(q, like); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	})
	return e
}

func (e *dirEnv) sync() *db.DirectorySyncLog {
	e.t.Helper()
	l, err := e.svc.Sync(context.Background(), e.org.ID)
	if err != nil {
		e.t.Fatalf("sync: %v", err)
	}
	return l
}

func (e *dirEnv) staff() map[string]db.StaffMember {
	e.t.Helper()
	list, err := e.db.ListStaff(e.org.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]db.StaffMember{}
	for _, s := range list {
		out[s.GUID] = s
	}
	return out
}

func TestSyncAndSignIn(t *testing.T) {
	e := newDirEnv(t)
	ivan := Entry{DN: "CN=Ivan,OU=Staff", GUID: "11111111-1111-1111-1111-111111111111", Mail: "ivan@" + e.d1, Login: "ivanov@" + e.d1}
	anna := Entry{DN: "CN=Anna,OU=Staff", GUID: "22222222-2222-2222-2222-222222222222", Mail: "anna@" + e.d2, Login: "anna@" + e.other}
	boris := Entry{DN: "CN=Boris", GUID: "33333333-3333-3333-3333-333333333333", Mail: "boris@" + e.d1, Disabled: true}
	alien := Entry{DN: "CN=Alien", GUID: "44444444-4444-4444-4444-444444444444", Mail: "alien@" + e.other}
	nomail := Entry{DN: "CN=Nomail", GUID: "55555555-5555-5555-5555-555555555555"}
	e.dir.entries = []Entry{ivan, anna, boris, alien, nomail}
	e.dir.passwords[ivan.GUID], e.dir.passwords[anna.GUID], e.dir.passwords[boris.GUID] = "good", "good", "good"

	l := e.sync()
	if l.Found != 5 || l.Added != 3 {
		t.Fatalf("first sync: %+v\n%s", l, l.Details)
	}
	for _, want := range []string{"alien@" + e.other + " не на домене организации", "нет адреса почты"} {
		if !strings.Contains(l.Details, want) {
			t.Errorf("details lack %q:\n%s", want, l.Details)
		}
	}
	st := e.staff()
	if st[ivan.GUID].Address != ivan.Mail || st[ivan.GUID].Login != ivan.Login || st[ivan.GUID].Blocked {
		t.Errorf("ivan: %+v", st[ivan.GUID])
	}
	if st[anna.GUID].Login != "" {
		t.Errorf("anna's login on a foreign domain kept: %q", st[anna.GUID].Login)
	}
	if !st[boris.GUID].Blocked {
		t.Error("disabled boris is not blocked")
	}

	// Вход: адрес, UPN, регистр — да; неверный пароль, пустой, отключённый — нет.
	for _, c := range []struct {
		login, pw string
		want      error
	}{
		{ivan.Mail, "good", nil},
		{strings.ToUpper(ivan.Login), "good", nil},
		{anna.Mail, "good", nil},
		{ivan.Mail, "bad", db.ErrInvalidCredentials},
		{ivan.Mail, "", db.ErrInvalidCredentials},
		{anna.Login, "good", db.ErrInvalidCredentials}, // UPN на чужом домене не принимается
	} {
		_, err := e.db.AuthenticateProtocol(c.login, c.pw)
		if !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
			t.Errorf("AuthenticateProtocol(%s, %q) = %v, want %v", c.login, c.pw, err, c.want)
		}
	}
	if u, err := e.db.UserByLogin(ivan.Login); err != nil || u.ID != st[ivan.GUID].UserID {
		t.Errorf("web login by UPN: %v %v", u, err)
	}
	calls := e.dir.authCalls
	if _, err := e.db.AuthenticateProtocol(boris.Mail, "good"); err != db.ErrInvalidCredentials {
		t.Errorf("blocked boris: %v", err)
	}
	if e.dir.authCalls != calls {
		t.Error("blocked person's password went to the directory")
	}

	// Каталог не отвечает — отказ, но не «неверный пароль».
	e.dir.unavailable = true
	if _, err := e.db.AuthenticateProtocol(ivan.Mail, "good"); err != db.ErrDirectoryUnavailable {
		t.Errorf("directory down: %v", err)
	}
	e.dir.unavailable = false

	// Адрес домена организации не превращается в пользователя сервера с тем же
	// именем; на домене без организации — как раньше.
	hash, _ := bcrypt.GenerateFromPassword([]byte("srvpass"), bcrypt.MinCost)
	srvUser, err := e.db.CreateUser(e.tag+"u", string(hash), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AuthenticateProtocol(srvUser.Username+"@"+e.d1, "srvpass"); err == nil {
		t.Error("org domain address fell back to a server user")
	}
	if _, err := e.db.AuthenticateProtocol(srvUser.Username+"@"+e.other, "srvpass"); err != nil {
		t.Errorf("non-org domain lost the old fallback: %v", err)
	}

	// Подбор пароля: порог каталога 5 — сервер спрашивает каталог 3 раза и
	// перестаёт, даже с верным паролем, пока не пройдёт окно.
	calls = e.dir.authCalls
	for i := 0; i < 6; i++ {
		_, _ = e.db.AuthenticateProtocol(anna.Mail, fmt.Sprintf("wrong-%d", i))
	}
	if got := e.dir.authCalls - calls; got != 3 {
		t.Errorf("wrong passwords sent to the directory: %d, want 3", got)
	}
	if _, err := e.db.AuthenticateProtocol(anna.Mail, "good"); err != db.ErrInvalidCredentials {
		t.Errorf("right password while held back: %v", err)
	}
	e.svc.now = func() time.Time { return time.Now().Add(31 * time.Minute) }
	if _, err := e.db.AuthenticateProtocol(anna.Mail, "good"); err != nil {
		t.Errorf("after the window: %v", err)
	}
	e.svc.now = time.Now

	// Второй проход: Иван сменил адрес и отключён, Анна ушла, Борис вернулся.
	ivan.Mail, ivan.Disabled = "i.ivanov@"+e.d2, true
	boris.Disabled = false
	e.dir.entries = []Entry{ivan, boris}
	e.revoked = nil
	l = e.sync()
	st = e.staff()
	if st[ivan.GUID].Address != ivan.Mail || !st[ivan.GUID].Blocked {
		t.Errorf("ivan after move+disable: %+v", st[ivan.GUID])
	}
	if !st[anna.GUID].Blocked || st[anna.GUID].Address != anna.Mail {
		t.Errorf("anna gone from directory: %+v", st[anna.GUID])
	}
	if st[boris.GUID].Blocked {
		t.Error("re-enabled boris still blocked")
	}
	if l.Blocked != 2 || l.Unblocked != 1 || len(e.revoked) != 2 {
		t.Errorf("second sync: %+v revoked %v\n%s", l, e.revoked, l.Details)
	}

	// Пустой ответ при живых сотрудниках — ошибка, никого не блокируем.
	e.dir.entries = nil
	if _, err := e.svc.Sync(context.Background(), e.org.ID); err == nil {
		t.Fatal("empty directory answer accepted")
	}
	if e.staff()[boris.GUID].Blocked {
		t.Error("empty answer blocked people")
	}

	// Адрес уже занят ящиком, заведённым вручную, — не перехватываем.
	e.dir.entries = []Entry{boris, {DN: "CN=Dup", GUID: "66666666-6666-6666-6666-666666666666", Mail: "boris@" + e.d1}}
	l = e.sync()
	if l.Added != 0 || !strings.Contains(l.Details, "уже занят") {
		t.Errorf("taken address: %+v\n%s", l, l.Details)
	}
}

// Карточка из каталога: поля, руководитель, фото (docs/corporate-plan.md, 2).
func TestSyncCards(t *testing.T) {
	e := newDirEnv(t)
	jpg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 64)...)
	boss := Entry{DN: "CN=Boss,OU=Staff,DC=x", GUID: "aaaaaaaa-1111-1111-1111-111111111111", Mail: "boss@" + e.d1, Name: "Boss"}
	ivan := Entry{DN: "CN=Ivan,OU=Staff,DC=x", GUID: "bbbbbbbb-1111-1111-1111-111111111111", Mail: "ivan@" + e.d1, Name: "Иванов Иван",
		JobTitle: "Инженер", Department: "ИТ", Phone: "101", Mobile: "+7 900", ManagerDN: "cn=boss, ou=staff, dc=x", Photo: jpg}
	// Руководитель в ответе позже подчинённого.
	e.dir.entries = []Entry{ivan, boss}
	card := func(guid string) db.StaffCard {
		t.Helper()
		c, err := e.db.GetStaffCard(e.org.ID, e.staff()[guid].MailboxID)
		if err != nil {
			t.Fatal(err)
		}
		return *c
	}
	if l := e.sync(); l.Added != 2 || l.Updated != 0 {
		t.Fatalf("first sync: %+v\n%s", l, l.Details)
	}
	c := card(ivan.GUID)
	if c.FullName != ivan.Name || c.JobTitle != "Инженер" || c.Department != "ИТ" || c.Phone != "101" || c.Mobile != "+7 900" ||
		c.ManagerName != "Boss" || c.PhotoSource != db.PhotoFromDirectory || !c.Managed {
		t.Fatalf("card: %+v", c)
	}
	if l := e.sync(); l.Updated != 0 || l.Details != "" {
		t.Errorf("nothing changed, but: %+v\n%s", l, l.Details)
	}

	// Поля сменились и опустели, фото из каталога убрали.
	ivan.JobTitle, ivan.Mobile, ivan.ManagerDN, ivan.Photo = "Ведущий инженер", "", "CN=Outsider,DC=x", nil
	e.dir.entries = []Entry{ivan, boss}
	l := e.sync()
	c = card(ivan.GUID)
	if l.Updated != 1 || c.JobTitle != "Ведущий инженер" || c.Mobile != "" || c.ManagerID != 0 || c.PhotoHash != "" {
		t.Errorf("after change: %+v\n%+v", l, c)
	}
	if !strings.Contains(l.Details, "должность, мобильный, руководитель, фото") || strings.Contains(l.Details, "Ведущий") {
		t.Errorf("log must name the fields, not the data:\n%s", l.Details)
	}

	// Своё фото сотрудника синхронизация не трогает, фото из каталога — главнее.
	if err := e.db.SetStaffPhoto(c.MailboxID, []byte("own"), "image/jpeg", db.PhotoFromPerson); err != nil {
		t.Fatal(err)
	}
	e.sync()
	if c = card(ivan.GUID); c.PhotoSource != db.PhotoFromPerson {
		t.Errorf("own photo lost: %+v", c)
	}
	ivan.Photo = []byte("GIF89a not for us")
	e.dir.entries = []Entry{ivan, boss}
	if l = e.sync(); !strings.Contains(l.Details, "фото в каталоге не подходит") || card(ivan.GUID).PhotoSource != db.PhotoFromPerson {
		t.Errorf("unsuitable photo: %s", l.Details)
	}
	ivan.Photo = jpg
	e.dir.entries = []Entry{ivan, boss}
	e.sync()
	if c = card(ivan.GUID); c.PhotoSource != db.PhotoFromDirectory {
		t.Errorf("directory photo did not win: %+v", c)
	}

	// Каталог отключили — карточку дальше ведёт администратор.
	if err := e.db.DeleteOrgDirectory(e.org.ID); err != nil {
		t.Fatal(err)
	}
	if card(ivan.GUID).Managed {
		t.Error("card still read-only without a directory")
	}
}
