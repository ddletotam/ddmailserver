package directory

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// Service checks staff passwords and keeps the staff of every organization
// in step with its directory.
type Service struct {
	db     *db.DB
	revoke func(userID int64) // closes open sessions of a blocked person

	mu      sync.Mutex
	strikes map[string]*strikes // org:guid → wrong passwords sent to the directory
	running map[int64]bool      // organizations being synchronized now
	now     func() time.Time

	// The directory itself; replaced in tests.
	search       func(context.Context, *Config) ([]Entry, error)
	authenticate func(ctx context.Context, c *Config, guid, password string) (*Entry, error)
}

type strikes struct {
	n     int
	first time.Time
}

// New makes the service; revoke may be nil.
func New(database *db.DB, revoke func(userID int64)) *Service {
	if revoke == nil {
		revoke = func(int64) {}
	}
	return &Service{db: database, revoke: revoke, strikes: map[string]*strikes{}, running: map[int64]bool{}, now: time.Now,
		search: Search, authenticate: Authenticate}
}

// ConfigFrom turns the stored directory into a connection config.
func ConfigFrom(d *db.OrgDirectory) *Config {
	window := time.Duration(d.LockoutWindowMinutes) * time.Minute
	if window <= 0 {
		window = 30 * time.Minute
	}
	interval := time.Duration(d.SyncIntervalMinutes) * time.Minute
	if interval < time.Minute {
		interval = 15 * time.Minute
	}
	return &Config{
		OrgID: d.OrgID, Kind: d.Kind, URLs: strings.Fields(d.URLs), StartTLS: d.StartTLS, CAPEM: d.CAPEM,
		BindDN: d.BindDN, BindPassword: d.BindPassword, BaseDN: d.BaseDN, UserFilter: d.UserFilter,
		LockoutThreshold: d.LockoutThreshold, LockoutWindow: window, SyncInterval: interval, Enabled: d.Enabled,
	}
}

// strikeLimit: how many wrong passwords this server sends to the directory
// for one person before it stops asking. Two below the directory's own
// threshold — the person's other devices and Windows sign-in count there
// too — so a password guesser on IMAP never locks anyone out of Windows.
func strikeLimit(threshold int) int {
	if threshold <= 0 {
		return 0
	}
	if threshold <= 3 {
		return 1
	}
	return threshold - 2
}

// CheckPassword is db.DirectoryPasswordCheck: the password of a member of
// staff, checked in their organization's directory.
func (s *Service) CheckPassword(u *models.User, password string) error {
	stored, err := s.db.GetOrgDirectory(u.DirOrgID)
	if err != nil {
		if !errors.Is(err, db.ErrNoDirectory) {
			log.Printf("directory: org %d: %v", u.DirOrgID, err)
		}
		return db.ErrDirectoryUnavailable
	}
	if !stored.Enabled {
		return db.ErrDirectoryUnavailable
	}
	cfg := ConfigFrom(stored)
	guid, err := s.db.GetStaffGUID(u.ID)
	if err != nil || guid == "" {
		return db.ErrInvalidCredentials
	}
	key := fmt.Sprintf("%d:%s", u.DirOrgID, guid)
	if limit := strikeLimit(cfg.LockoutThreshold); limit > 0 {
		s.mu.Lock()
		st := s.strikes[key]
		if st != nil && s.now().Sub(st.first) > cfg.LockoutWindow {
			delete(s.strikes, key)
			st = nil
		}
		refused := st != nil && st.n >= limit
		s.mu.Unlock()
		if refused {
			log.Printf("directory: %s: %d wrong passwords, not asking the directory until the window passes", u.Username, limit)
			return db.ErrInvalidCredentials
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	entry, err := s.authenticate(ctx, cfg, guid, password)
	switch {
	case errors.Is(err, ErrUnavailable):
		log.Printf("directory: org %d: %v", u.DirOrgID, err)
		return db.ErrDirectoryUnavailable
	case errors.Is(err, ErrBadCredentials):
		if entry != nil && entry.Disabled {
			// Disabled since the last sync: block now, not at the next run.
			if !u.DirBlocked {
				if err := s.db.UpdateStaff(u.ID, entry.DN, s.orgLogin(cfg.OrgID, entry.Login), true); err == nil {
					s.revoke(u.ID)
				}
			}
			return db.ErrInvalidCredentials
		}
		if entry != nil { // the password was tried: the directory counted it
			s.mu.Lock()
			st := s.strikes[key]
			if st == nil {
				st = &strikes{first: s.now()}
				s.strikes[key] = st
			}
			st.n++
			s.mu.Unlock()
		}
		return db.ErrInvalidCredentials
	case err != nil:
		log.Printf("directory: org %d: %v", u.DirOrgID, err)
		return db.ErrDirectoryUnavailable
	}
	s.mu.Lock()
	delete(s.strikes, key)
	s.mu.Unlock()
	return nil
}

// orgLogin keeps a directory login only when its domain is one of the
// organization's (docs/corporate-plan.md, 1.3): anything else would let a
// directory hand out sign-in names on somebody else's domain.
func (s *Service) orgLogin(orgID int64, login string) string {
	_, domain, ok := strings.Cut(login, "@")
	if !ok {
		return ""
	}
	d, err := s.db.GetDomainByName(domain)
	if err != nil || d.OrganizationID != orgID {
		return ""
	}
	return login
}

// Test checks a configuration without saving it.
func (s *Service) Test(ctx context.Context, cfg *Config) (*TestResult, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return Test(ctx, cfg)
}

// ErrSyncRunning: a synchronization of this organization is under way.
var ErrSyncRunning = errors.New("synchronization is already running")

// Sync brings the organization's staff in step with its directory and
// records the run.
func (s *Service) Sync(ctx context.Context, orgID int64) (*db.DirectorySyncLog, error) {
	s.mu.Lock()
	if s.running[orgID] {
		s.mu.Unlock()
		return nil, ErrSyncRunning
	}
	s.running[orgID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, orgID)
		s.mu.Unlock()
	}()

	l := &db.DirectorySyncLog{OrgID: orgID, StartedAt: timeutil.Now()}
	err := s.sync(ctx, orgID, l)
	l.FinishedAt = timeutil.Now()
	l.OK = err == nil
	if err != nil {
		l.Error = err.Error()
	}
	if rerr := s.db.RecordDirectorySync(l); rerr != nil {
		log.Printf("directory: org %d: record sync: %v", orgID, rerr)
	}
	log.Printf("directory: org %d sync: found %d, added %d, updated %d, blocked %d, unblocked %d, error %q",
		orgID, l.Found, l.Added, l.Updated, l.Blocked, l.Unblocked, l.Error)
	return l, err
}

func (s *Service) sync(ctx context.Context, orgID int64, l *db.DirectorySyncLog) error {
	stored, err := s.db.GetOrgDirectory(orgID)
	if err != nil {
		return err
	}
	cfg := ConfigFrom(stored)
	entries, err := s.search(ctx, cfg)
	if err != nil {
		return err
	}
	l.Found = len(entries)

	domains, err := s.db.GetDomainsByOrganization(orgID)
	if err != nil {
		return err
	}
	domainIDs := map[string]int64{}
	for _, d := range domains {
		if d.Verified {
			domainIDs[d.Domain] = d.ID
		}
	}
	staff, err := s.db.ListStaff(orgID)
	if err != nil {
		return err
	}
	byGUID := map[string]*db.StaffMember{}
	for i := range staff {
		byGUID[staff[i].GUID] = &staff[i]
	}
	// An empty answer to a filter that used to find people is a broken
	// filter or base DN far more often than "everybody left": blocking the
	// whole company on it would be the worst possible outcome.
	if len(entries) == 0 && len(staff) > 0 {
		return fmt.Errorf("каталог не вернул ни одного сотрудника, а у организации их %d — проверьте фильтр и base DN; никого не блокировали", len(staff))
	}

	var details []string
	defer func() { l.Details = strings.Join(details, "\n") }()
	note := func(format string, a ...any) { details = append(details, fmt.Sprintf(format, a...)) }
	seen := map[string]bool{}
	added, updated := map[string]bool{}, map[string]bool{} // by GUID
	for _, e := range entries {
		if e.GUID == "" {
			note("! %s: нет идентификатора (objectGUID/entryUUID) — пропущен", e.DN)
			continue
		}
		seen[e.GUID] = true
		local, domain, ok := strings.Cut(e.Mail, "@")
		if !ok || local == "" {
			note("! %s: нет адреса почты — пропущен", e.DN)
			continue
		}
		domainID, ok := domainIDs[domain]
		if !ok {
			note("! %s: адрес %s не на домене организации — пропущен", e.DN, e.Mail)
			continue
		}
		login := s.orgLogin(orgID, e.Login)
		if login == e.Mail {
			login = ""
		}

		m := byGUID[e.GUID]
		if m == nil {
			_, err := s.db.CreateStaff(orgID, e.GUID, e.DN, login, domainID, local, e.Disabled)
			if errors.Is(err, db.ErrAddressTaken) {
				note("! %s: адрес %s уже занят другим ящиком — не заведён", e.DN, e.Mail)
				continue
			}
			if err != nil {
				note("! %s: %v", e.DN, err)
				continue
			}
			added[e.GUID] = true
			if e.Disabled {
				note("+ %s (отключён в каталоге — заведён заблокированным)", e.Mail)
			} else {
				note("+ %s", e.Mail)
			}
			continue
		}

		changed := m.DN != e.DN || m.Login != login || m.Blocked != e.Disabled
		if m.Address != e.Mail && m.MailboxID != 0 {
			if err := s.db.MoveStaffMailbox(m.MailboxID, domainID, local); err != nil {
				note("! %s: адрес сменился на %s, но он занят — оставлен %s", m.Address, e.Mail, m.Address)
			} else {
				note("~ %s → %s", m.Address, e.Mail)
				changed = true
			}
		}
		if !changed {
			continue
		}
		if err := s.db.UpdateStaff(m.UserID, e.DN, login, e.Disabled); err != nil {
			note("! %s: %v", e.Mail, err)
			continue
		}
		updated[e.GUID] = true
		switch {
		case e.Disabled && !m.Blocked:
			l.Blocked++
			s.revoke(m.UserID)
			note("⊘ %s: отключён в каталоге — заблокирован", e.Mail)
		case !e.Disabled && m.Blocked:
			l.Unblocked++
			note("✓ %s: снова активен — разблокирован", e.Mail)
		}
	}
	for _, m := range staff {
		if seen[m.GUID] || m.Blocked {
			continue
		}
		// Deleted or out of the staff filter: blocked, nothing deleted — the
		// mail may still be needed (docs/corporate-plan.md, 1.4).
		if err := s.db.UpdateStaff(m.UserID, m.DN, m.Login, true); err != nil {
			note("! %s: %v", m.Address, err)
			continue
		}
		l.Blocked++
		updated[m.GUID] = true
		s.revoke(m.UserID)
		note("⊘ %s: нет в каталоге или вне фильтра — заблокирован", m.Address)
	}
	err = s.syncCards(orgID, entries, added, updated, note)
	l.Added, l.Updated = len(added), len(updated)
	return err
}

// Run synchronizes every enabled directory on its interval until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s.syncDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) syncDue(ctx context.Context) {
	dirs, err := s.db.ListEnabledDirectories()
	if err != nil {
		log.Printf("directory: %v", err)
		return
	}
	for _, d := range dirs {
		cfg := ConfigFrom(d)
		if d.LastSyncAt != 0 && timeutil.FromMs(d.LastSyncAt).Add(cfg.SyncInterval).After(s.now()) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		_, _ = s.Sync(sctx, d.OrgID)
		cancel()
	}
}
