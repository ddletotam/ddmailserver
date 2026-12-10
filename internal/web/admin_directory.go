package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/directory"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
)

// The directory of an organization (docs/corporate-plan.md, 1.2–1.4): the
// server administrator or the organization's own administrator connects it,
// tests it and runs the synchronization.

// SetDirectory plugs in the directory service.
func (s *Server) SetDirectory(d *directory.Service) { s.directory = d }

// adminOrg resolves {org} for a page or API call: the organization must exist
// and the administrator must be allowed to manage it.
func (s *Server) adminOrg(w http.ResponseWriter, r *http.Request) (int64, bool) {
	orgID, ok := orgPathID(w, r)
	if !ok {
		return 0, false
	}
	if !mayManageOrg(s.GetUserFromContext(r.Context()), orgID) {
		respondError(w, http.StatusNotFound, "organization not found")
		return 0, false
	}
	if _, err := s.database.GetOrganization(orgID); err != nil {
		respondError(w, http.StatusNotFound, "organization not found")
		return 0, false
	}
	return orgID, true
}

// directoryFromForm reads the form into a stored directory; the password is
// empty when the field was left blank (keep the stored one).
func directoryFromForm(r *http.Request, orgID int64) *db.OrgDirectory {
	atoi := func(name string, def int) int {
		v, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
		if err != nil {
			return def
		}
		return v
	}
	return &db.OrgDirectory{
		OrgID:                orgID,
		Kind:                 strings.TrimSpace(r.FormValue("kind")),
		URLs:                 strings.Join(strings.Fields(r.FormValue("urls")), " "),
		StartTLS:             r.FormValue("start_tls") != "",
		CAPEM:                strings.TrimSpace(r.FormValue("ca_pem")),
		BindDN:               strings.TrimSpace(r.FormValue("bind_dn")),
		BindPassword:         r.FormValue("bind_password"),
		BaseDN:               strings.TrimSpace(r.FormValue("base_dn")),
		UserFilter:           strings.TrimSpace(r.FormValue("user_filter")),
		LockoutThreshold:     atoi("lockout_threshold", 0),
		LockoutWindowMinutes: atoi("lockout_window_minutes", 30),
		SyncIntervalMinutes:  atoi("sync_interval_minutes", 15),
		Enabled:              r.FormValue("enabled") != "",
	}
}

// formConfig: the form as a connection config, with the stored password
// filled in when the field was left blank.
func (s *Server) formConfig(r *http.Request, orgID int64) (*db.OrgDirectory, *directory.Config) {
	d := directoryFromForm(r, orgID)
	withPassword := *d
	if withPassword.BindPassword == "" {
		if stored, err := s.database.GetOrgDirectory(orgID); err == nil {
			withPassword.BindPassword = stored.BindPassword
		}
	}
	return d, directory.ConfigFrom(&withPassword)
}

// HandleAdminSaveDirectory stores the organization's directory.
func (s *Server) HandleAdminSaveDirectory(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	d, cfg := s.formConfig(r, orgID)
	if err := cfg.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if d.SyncIntervalMinutes < 5 || d.SyncIntervalMinutes > 24*60 {
		respondError(w, http.StatusBadRequest, "интервал синхронизации — от 5 минут до суток")
		return
	}
	if d.LockoutWindowMinutes < 1 || d.LockoutWindowMinutes > 24*60 {
		respondError(w, http.StatusBadRequest, "окно сброса счётчика — от 1 минуты до суток")
		return
	}
	if err := s.database.SaveOrgDirectory(d); err != nil {
		log.Printf("admin save directory: %v", err)
		respondError(w, http.StatusInternalServerError, "save failed")
		return
	}
	state := "выключен"
	if d.Enabled {
		state = "включён"
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), orgID, "directory.save", "organization", orgID,
		d.Kind+" "+d.URLs+", "+state)
	respondJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

// HandleAdminDeleteDirectory disconnects the directory. Staff stay but
// cannot sign in until a directory is connected again.
func (s *Server) HandleAdminDeleteDirectory(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	if err := s.database.DeleteOrgDirectory(orgID); err != nil {
		respondError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), orgID, "directory.delete", "organization", orgID, "")
	respondJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

type directoryTestResult struct {
	Found  int               `json:"found"`
	Sample []directory.Entry `json:"sample"`
}

// HandleAdminTestDirectory checks the form's settings: connection, service
// account, how many people the filter finds, and how the first are mapped.
func (s *Server) HandleAdminTestDirectory(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	if s.directory == nil {
		respondError(w, http.StatusServiceUnavailable, "каталоги не подключены")
		return
	}
	_, cfg := s.formConfig(r, orgID)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := s.directory.Test(ctx, cfg)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, directoryTestResult{Found: res.Found, Sample: res.Sample})
}

// HandleAdminSyncDirectory runs the synchronization now.
func (s *Server) HandleAdminSyncDirectory(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	if s.directory == nil {
		respondError(w, http.StatusServiceUnavailable, "каталоги не подключены")
		return
	}
	stored, err := s.database.GetOrgDirectory(orgID)
	if err != nil {
		respondError(w, http.StatusBadRequest, "каталог не настроен")
		return
	}
	if !stored.Enabled {
		respondError(w, http.StatusBadRequest, "каталог выключен — включите и сохраните")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	l, err := s.directory.Sync(ctx, orgID)
	if errors.Is(err, directory.ErrSyncRunning) {
		respondError(w, http.StatusConflict, "синхронизация уже идёт")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), orgID, "directory.sync", "organization", orgID, "")
	if err != nil {
		respondError(w, http.StatusBadGateway, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]int{"found": l.Found, "added": l.Added, "updated": l.Updated,
		"blocked": l.Blocked, "unblocked": l.Unblocked})
}

type directorySyncRow struct {
	When                                      string
	OK                                        bool
	Found, Added, Updated, Blocked, Unblocked int
	Error                                     string
	Details                                   []string
}

// HandleAdminDirectoryPage: settings, staff and the synchronization log.
func (s *Server) HandleAdminDirectoryPage(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	user := s.GetUserFromContext(r.Context())
	org, _ := s.database.GetOrganization(orgID)
	d, err := s.database.GetOrgDirectory(orgID)
	configured := err == nil
	if errors.Is(err, db.ErrNoDirectory) {
		d = &db.OrgDirectory{OrgID: orgID, Kind: directory.KindAD, UserFilter: directory.DefaultFilter(directory.KindAD),
			LockoutWindowMinutes: 30, SyncIntervalMinutes: 15}
	} else if err != nil {
		log.Printf("admin directory page: %v", err)
		d = &db.OrgDirectory{OrgID: orgID}
	}
	staff, err := s.database.ListStaff(orgID)
	if err != nil {
		log.Printf("admin directory page: staff: %v", err)
	}
	var runs []directorySyncRow
	if logs, err := s.database.ListDirectorySyncLog(orgID, 20); err == nil {
		for _, l := range logs {
			row := directorySyncRow{When: timeutil.FromMs(l.StartedAt).Format("2006-01-02 15:04:05"), OK: l.OK,
				Found: l.Found, Added: l.Added, Updated: l.Updated, Blocked: l.Blocked, Unblocked: l.Unblocked, Error: l.Error}
			if l.Details != "" {
				row.Details = strings.Split(l.Details, "\n")
			}
			runs = append(runs, row)
		}
	}
	lastSync := ""
	if d.LastSyncAt != 0 {
		lastSync = timeutil.FromMs(d.LastSyncAt).Format("2006-01-02 15:04:05")
	}
	d.BindPassword = "" // never back to the page
	s.renderTemplate(w, "admin_directory.html", struct {
		PageData
		OrgID       int64
		OrgName     string
		Dir         *db.OrgDirectory
		Configured  bool
		HasPassword bool
		LastSync    string
		Staff       []db.StaffMember
		Runs        []directorySyncRow
		FilterAD    string
		FilterLDAP  string
		ServerAdmin bool
	}{
		PageData: PageData{Title: "Каталог", User: user}, OrgID: orgID, OrgName: org.Name, Dir: d,
		Configured: configured, HasPassword: configured, LastSync: lastSync, Staff: staff, Runs: runs,
		FilterAD: directory.DefaultFilter(directory.KindAD), FilterLDAP: directory.DefaultFilter(directory.KindLDAP),
		ServerAdmin: user.IsServerAdmin(),
	})
}
