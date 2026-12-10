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
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/gorilla/mux"
)

// Organizations (docs/corporate-plan.md, stage 1.1). The server administrator
// creates organizations, gives them domains and appoints their
// administrators; an organization administrator manages only its domains,
// mailboxes and administrators.

const maxOrgNameLength = 200

// serverAdminOnly: the handler is for the server administrator; an
// organization administrator gets 403 (page or API alike).
func (s *Server) serverAdminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.GetUserFromContext(r.Context())
		if u == nil || !u.IsServerAdmin() {
			respondError(w, http.StatusForbidden, "только для администратора сервера")
			return
		}
		next(w, r)
	}
}

// adminMayManageDomain: the server administrator manages every domain, an
// organization administrator — only the organization's.
func adminMayManageDomain(admin *models.User, d *models.Domain) bool {
	if admin == nil || d == nil {
		return false
	}
	return admin.IsServerAdmin() || (admin.IsOrgAdmin() && d.OrganizationID == admin.AdminOrgID)
}

// adminDomain loads the {id} domain and checks the administrator may manage
// it. A domain of another organization looks like a missing one.
func (s *Server) adminDomain(w http.ResponseWriter, r *http.Request, id int64) (*models.Domain, bool) {
	d, err := s.database.GetDomainByID(id)
	if err != nil || !adminMayManageDomain(s.GetUserFromContext(r.Context()), d) {
		respondError(w, http.StatusNotFound, "domain not found")
		return nil, false
	}
	return d, true
}

// adminMailboxDomain loads the mailbox {id} and its domain, checking access
// the same way.
func (s *Server) adminMailboxDomain(w http.ResponseWriter, r *http.Request, id int64) (*models.Mailbox, *models.Domain, bool) {
	mb, err := s.database.GetMailboxByID(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "mailbox not found")
		return nil, nil, false
	}
	d, err := s.database.GetDomainByID(mb.DomainID)
	if err != nil || !adminMayManageDomain(s.GetUserFromContext(r.Context()), d) {
		respondError(w, http.StatusNotFound, "mailbox not found")
		return nil, nil, false
	}
	return mb, d, true
}

func validOrgName(name string) bool {
	return name != "" && len(name) <= maxOrgNameLength && !strings.ContainsAny(name, "\r\n\t")
}

func orgPathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(mux.Vars(r)["org"], 10, 64)
	if err != nil || id <= 0 {
		respondError(w, http.StatusBadRequest, "invalid organization")
		return 0, false
	}
	return id, true
}

// HandleAdminCreateOrganization: server administrator only.
func (s *Server) HandleAdminCreateOrganization(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if !validOrgName(name) {
		respondError(w, http.StatusBadRequest, "Название организации — от 1 до 200 символов в одну строку")
		return
	}
	o, err := s.database.CreateOrganization(name)
	if errors.Is(err, db.ErrOrgNameTaken) {
		respondError(w, http.StatusConflict, "Организация с таким названием уже есть")
		return
	}
	if err != nil {
		log.Printf("admin create organization: %v", err)
		respondError(w, http.StatusInternalServerError, "create failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), o.ID, "org.create", "organization", o.ID, name)
	respondJSON(w, http.StatusCreated, map[string]int64{"id": o.ID})
}

// HandleAdminRenameOrganization: server administrator only.
func (s *Server) HandleAdminRenameOrganization(w http.ResponseWriter, r *http.Request) {
	id, ok := orgPathID(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if !validOrgName(name) {
		respondError(w, http.StatusBadRequest, "Название организации — от 1 до 200 символов в одну строку")
		return
	}
	switch err := s.database.RenameOrganization(id, name); {
	case errors.Is(err, db.ErrOrgNotFound):
		respondError(w, http.StatusNotFound, "organization not found")
		return
	case errors.Is(err, db.ErrOrgNameTaken):
		respondError(w, http.StatusConflict, "Организация с таким названием уже есть")
		return
	case err != nil:
		log.Printf("admin rename organization: %v", err)
		respondError(w, http.StatusInternalServerError, "rename failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), id, "org.rename", "organization", id, name)
	respondJSON(w, http.StatusOK, map[string]bool{"renamed": true})
}

// HandleAdminDeleteOrganization: server administrator only; the organization
// must have no domains. Its administrators are deleted with it.
func (s *Server) HandleAdminDeleteOrganization(w http.ResponseWriter, r *http.Request) {
	id, ok := orgPathID(w, r)
	if !ok {
		return
	}
	o, err := s.database.GetOrganization(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "organization not found")
		return
	}
	admins, err := s.database.DeleteOrganization(id)
	switch {
	case errors.Is(err, db.ErrOrgNotFound):
		respondError(w, http.StatusNotFound, "organization not found")
		return
	case errors.Is(err, db.ErrOrgHasDomains):
		respondError(w, http.StatusConflict, "У организации есть домены: сначала удалите их или выведите из организации")
		return
	case err != nil:
		log.Printf("admin delete organization: %v", err)
		respondError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	for _, a := range admins {
		s.revokeSessions(a)
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), id, "org.delete", "organization", id, o.Name)
	respondJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// HandleAdminSetDomainOrganization moves a domain into an organization
// (organization_id) or out of any (0). Server administrator only.
func (s *Server) HandleAdminSetDomainOrganization(w http.ResponseWriter, r *http.Request) {
	id, ok := adminPathID(w, r)
	if !ok {
		return
	}
	d, err := s.database.GetDomainByID(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "domain not found")
		return
	}
	orgID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("organization_id")), 10, 64)
	if err != nil || orgID < 0 {
		respondError(w, http.StatusBadRequest, "invalid organization")
		return
	}
	admin := s.GetUserFromContext(r.Context())
	switch err := s.database.SetDomainOrganization(id, orgID, admin.ID); {
	case errors.Is(err, db.ErrOrgNotFound):
		respondError(w, http.StatusNotFound, "organization not found")
		return
	case errors.Is(err, db.ErrDomainNotFound):
		respondError(w, http.StatusNotFound, "domain not found")
		return
	case err != nil:
		log.Printf("admin set domain organization: %v", err)
		respondError(w, http.StatusInternalServerError, "update failed")
		return
	}
	// Both organizations see the move in their logs.
	if d.OrganizationID != 0 && d.OrganizationID != orgID {
		s.auditAdminOrg(r, admin, d.OrganizationID, "domain.leave_org", "domain", id, d.Domain)
	}
	if orgID != 0 {
		s.auditAdminOrg(r, admin, orgID, "domain.join_org", "domain", id, d.Domain)
	}
	respondJSON(w, http.StatusOK, map[string]int64{"organization_id": orgID})
}

// HandleAdminVerifyDomain checks the DNS TXT record of a domain an
// organization administrator added and makes it the organization's.
func (s *Server) HandleAdminVerifyDomain(w http.ResponseWriter, r *http.Request) {
	id, ok := adminPathID(w, r)
	if !ok {
		return
	}
	d, ok := s.adminDomain(w, r, id)
	if !ok {
		return
	}
	if d.Verified {
		respondJSON(w, http.StatusOK, map[string]bool{"verified": true})
		return
	}
	if d.OrganizationID == 0 {
		respondError(w, http.StatusBadRequest, "domain not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	txts, err := s.lookupDomainTXT(ctx, d.Domain)
	if err != nil || !hasDomainVerifyRecord(txts, d.VerifyToken) {
		respondError(w, http.StatusConflict, "Запись подтверждения не найдена. Если только что добавили её — подождите несколько минут, пока DNS обновится.")
		return
	}
	if err := s.database.VerifyOrgDomain(d.ID, d.OrganizationID, models.DomainVerifiedDNSTXT); err != nil {
		if errors.Is(err, db.ErrDomainTaken) {
			respondError(w, http.StatusConflict, "Этот домен уже подтвердил кто-то другой")
			return
		}
		log.Printf("admin verify domain %s: %v", d.Domain, err)
		respondError(w, http.StatusInternalServerError, "Не получилось подтвердить домен")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), d.OrganizationID, "domain.verify", "domain", d.ID, d.Domain)
	respondJSON(w, http.StatusOK, map[string]bool{"verified": true})
}

// mayManageOrg: the server administrator, or an administrator of this very
// organization.
func mayManageOrg(admin *models.User, orgID int64) bool {
	return admin != nil && (admin.IsServerAdmin() || (admin.IsOrgAdmin() && admin.AdminOrgID == orgID))
}

// HandleAdminCreateOrgAdmin appoints an administrator of the organization;
// the generated password is returned once.
func (s *Server) HandleAdminCreateOrgAdmin(w http.ResponseWriter, r *http.Request) {
	orgID, ok := orgPathID(w, r)
	if !ok {
		return
	}
	admin := s.GetUserFromContext(r.Context())
	if !mayManageOrg(admin, orgID) {
		respondError(w, http.StatusNotFound, "organization not found")
		return
	}
	if _, err := s.database.GetOrganization(orgID); err != nil {
		respondError(w, http.StatusNotFound, "organization not found")
		return
	}
	name := strings.TrimSpace(r.FormValue("username"))
	if name == "" || len(name) > MaxUsernameLength || strings.ContainsAny(name, " @") {
		respondError(w, http.StatusBadRequest, "login must be non-empty, without spaces or @")
		return
	}
	if _, err := s.database.GetUserByUsername(name); err == nil {
		respondError(w, http.StatusConflict, "login is taken")
		return
	}
	password, err := RandomPassword(20)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "password generation failed")
		return
	}
	hash, err := HashPassword(password)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "password hashing failed")
		return
	}
	u, err := s.database.CreateOrgAdmin(name, hash, orgID)
	if err != nil {
		log.Printf("create org admin: %v", err)
		respondError(w, http.StatusInternalServerError, "create failed")
		return
	}
	s.auditAdminOrg(r, admin, orgID, "org_admin.create", "admin", u.ID, name)
	respondJSON(w, http.StatusCreated, map[string]string{"username": name, "password": password})
}

// HandleAdminDeleteOrgAdmin removes an administrator of the organization —
// never yourself. Domains and mailboxes registered under them pass to the
// administrator who deletes them.
func (s *Server) HandleAdminDeleteOrgAdmin(w http.ResponseWriter, r *http.Request) {
	orgID, ok := orgPathID(w, r)
	if !ok {
		return
	}
	admin := s.GetUserFromContext(r.Context())
	if !mayManageOrg(admin, orgID) {
		respondError(w, http.StatusNotFound, "organization not found")
		return
	}
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil || id <= 0 {
		respondError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if id == admin.ID {
		respondError(w, http.StatusBadRequest, "cannot delete yourself")
		return
	}
	target, err := s.database.GetUserByID(id)
	if err != nil || !target.IsOrgAdmin() || target.AdminOrgID != orgID {
		respondError(w, http.StatusNotFound, "administrator not found")
		return
	}
	if err := s.database.DeleteOrgAdmin(id, orgID, admin.ID); err != nil {
		log.Printf("delete org admin: %v", err)
		respondError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	s.revokeSessions(id)
	s.auditAdminOrg(r, admin, orgID, "org_admin.delete", "admin", id, target.Username)
	respondJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

type adminOrgRow struct {
	ID      int64
	Name    string
	Domains []string
	Admins  []adminUserRow
}

// HandleAdminOrganizationsPage: the organizations of the server, their
// domains and administrators. Server administrator only.
func (s *Server) HandleAdminOrganizationsPage(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	orgs, err := s.database.ListOrganizations()
	if err != nil {
		log.Printf("admin organizations: %v", err)
	}
	users, err := s.database.ListUsers()
	if err != nil {
		log.Printf("admin organizations: users: %v", err)
	}
	var rows []adminOrgRow
	for _, o := range orgs {
		row := adminOrgRow{ID: o.ID, Name: o.Name}
		if ds, err := s.database.GetDomainsByOrganization(o.ID); err == nil {
			for _, d := range ds {
				row.Domains = append(row.Domains, d.Domain)
			}
		} else {
			log.Printf("admin organizations: domains of %d: %v", o.ID, err)
		}
		row.Admins = orgAdminRows(users, o.ID, user.ID)
		rows = append(rows, row)
	}
	s.renderTemplate(w, "admin_orgs.html", struct {
		PageData
		Orgs []adminOrgRow
	}{PageData: PageData{Title: "Организации", User: user}, Orgs: rows})
}

// orgAdminRows: the administrators of one organization.
func orgAdminRows(users []*models.User, orgID, currentID int64) []adminUserRow {
	var rows []adminUserRow
	for _, u := range users {
		if u.IsOrgAdmin() && u.AdminOrgID == orgID {
			rows = append(rows, adminUserRow{ID: u.ID, Username: u.Username, IsCurrent: u.ID == currentID})
		}
	}
	return rows
}
