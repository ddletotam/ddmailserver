package web

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // uploads may be PNG
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/gorilla/mux"
)

// The staff directory of an organization (docs/corporate-plan.md, stage 2):
// people, shared mailboxes, rooms and equipment with their cards. What the
// AD/LDAP directory fills is read-only here.

var mailboxTypeNames = map[string]string{
	db.MailboxPerson:    "Сотрудник",
	db.MailboxShared:    "Общий ящик",
	db.MailboxRoom:      "Переговорка",
	db.MailboxEquipment: "Оборудование",
}

type staffRow struct {
	db.StaffCard
	TypeName string
}

// matches: every word of the query occurs somewhere on the card.
func (c *staffRow) matches(query string) bool {
	hay := strings.ToLower(strings.Join([]string{c.FullName, c.Address, c.JobTitle, c.Department, c.Phone, c.Mobile,
		c.Floor, c.Description}, "\n"))
	for _, w := range strings.Fields(strings.ToLower(query)) {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// HandleAdminStaffPage: the list with search and filters.
func (s *Server) HandleAdminStaffPage(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	user := s.GetUserFromContext(r.Context())
	org, err := s.database.GetOrganization(orgID)
	if err != nil {
		respondError(w, http.StatusNotFound, "organization not found")
		return
	}
	cards, err := s.database.ListStaffCards(orgID)
	if err != nil {
		log.Printf("admin staff page: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	query, typ, dep := strings.TrimSpace(r.FormValue("q")), r.FormValue("type"), r.FormValue("department")
	var rows []staffRow
	departments := map[string]bool{}
	for _, c := range cards {
		if c.Department != "" {
			departments[c.Department] = true
		}
		row := staffRow{StaffCard: c, TypeName: mailboxTypeNames[c.Type]}
		if (typ == "" || c.Type == typ) && (dep == "" || c.Department == dep) && row.matches(query) {
			rows = append(rows, row)
		}
	}
	var deps []string
	for d := range departments {
		deps = append(deps, d)
	}
	sort.Strings(deps)
	domains, err := s.database.GetDomainsByOrganization(orgID)
	if err != nil {
		log.Printf("admin staff page: domains: %v", err)
	}
	var verified []*models.Domain
	for _, d := range domains {
		if d.Verified {
			verified = append(verified, d)
		}
	}
	showMobile, err := s.database.OrgShowsMobile(orgID)
	if err != nil {
		log.Printf("admin staff page: %v", err)
	}
	s.renderTemplate(w, "admin_staff.html", struct {
		PageData
		OrgID                   int64
		OrgName                 string
		Rows                    []staffRow
		Total                   int
		Query, Type, Department string
		Departments             []string
		Types                   map[string]string
		Domains                 []*models.Domain
		ShowMobile              bool
	}{
		PageData: PageData{Title: "Сотрудники", User: user}, OrgID: orgID, OrgName: org.Name, Rows: rows, Total: len(cards),
		Query: query, Type: typ, Department: dep, Departments: deps, Types: mailboxTypeNames, Domains: verified,
		ShowMobile: showMobile,
	})
}

// staffCard resolves {org} and {id}.
func (s *Server) staffCard(w http.ResponseWriter, r *http.Request) (*db.StaffCard, bool) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return nil, false
	}
	id, ok := adminPathID(w, r)
	if !ok {
		return nil, false
	}
	c, err := s.database.GetStaffCard(orgID, id)
	if errors.Is(err, db.ErrCardNotFound) {
		respondError(w, http.StatusNotFound, "card not found")
		return nil, false
	}
	if err != nil {
		log.Printf("staff card %d: %v", id, err)
		respondError(w, http.StatusInternalServerError, "internal")
		return nil, false
	}
	return c, true
}

// HandleAdminStaffCardPage: one card.
func (s *Server) HandleAdminStaffCardPage(w http.ResponseWriter, r *http.Request) {
	c, ok := s.staffCard(w, r)
	if !ok {
		return
	}
	var people []db.StaffCard // who can be the manager
	if !c.Managed {
		cards, err := s.database.ListStaffCards(c.OrgID)
		if err != nil {
			log.Printf("staff card page: %v", err)
		}
		for _, p := range cards {
			if p.Type == db.MailboxPerson && p.MailboxID != c.MailboxID {
				people = append(people, p)
			}
		}
	}
	s.renderTemplate(w, "admin_staff_card.html", struct {
		PageData
		Card      *db.StaffCard
		TypeName  string
		Types     map[string]string
		People    []db.StaffCard
		EditPhoto bool
	}{
		PageData: PageData{Title: "Карточка", User: s.GetUserFromContext(r.Context())}, Card: c,
		TypeName: mailboxTypeNames[c.Type], Types: mailboxTypeNames, People: people, EditPhoto: !c.Managed,
	})
}

// cardFromForm reads the card; the fields of other mailbox types are emptied.
func (s *Server) cardFromForm(r *http.Request, orgID, self int64, typ string) (db.CardFields, error) {
	var f db.CardFields
	for _, v := range []struct {
		to          *string
		name, title string
		max         int
	}{
		{&f.FullName, "full_name", "название или ФИО", 256},
		{&f.JobTitle, "job_title", "должность", 256},
		{&f.Department, "department", "отдел", 256},
		{&f.Phone, "phone", "телефон", 64},
		{&f.Mobile, "mobile", "мобильный", 64},
		{&f.Floor, "floor", "этаж", 64},
		{&f.Description, "description", "описание", 2000},
	} {
		*v.to = strings.TrimSpace(r.FormValue(v.name))
		if v.name != "description" {
			*v.to = strings.Join(strings.Fields(*v.to), " ")
		}
		if !utf8.ValidString(*v.to) || utf8.RuneCountInString(*v.to) > v.max {
			return f, fmt.Errorf("слишком длинное поле «%s» (до %d знаков)", v.title, v.max)
		}
	}
	if typ == db.MailboxPerson {
		f.Floor, f.Description = "", ""
		if m := strings.ToLower(strings.TrimSpace(r.FormValue("manager"))); m != "" {
			cards, err := s.database.ListStaffCards(orgID)
			if err != nil {
				return f, errors.New("не удалось проверить руководителя")
			}
			for _, c := range cards {
				if strings.EqualFold(c.Address, m) && c.Type == db.MailboxPerson && c.MailboxID != self {
					f.ManagerID = c.MailboxID
				}
			}
			if f.ManagerID == 0 {
				return f, fmt.Errorf("руководитель %s: нет такого сотрудника в организации", m)
			}
		}
		return f, nil
	}
	f.JobTitle, f.Department, f.Mobile = "", "", ""
	if typ == db.MailboxShared {
		f.Floor = ""
	}
	if v := strings.TrimSpace(r.FormValue("capacity")); typ == db.MailboxRoom && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 10000 {
			return f, errors.New("вместимость — число от 0 до 10000")
		}
		f.Capacity = n
	}
	return f, nil
}

// HandleAdminSaveStaffCard stores a card the directory does not fill.
func (s *Server) HandleAdminSaveStaffCard(w http.ResponseWriter, r *http.Request) {
	c, ok := s.staffCard(w, r)
	if !ok {
		return
	}
	if c.Managed {
		respondError(w, http.StatusForbidden, "карточку ведёт каталог — измените данные в нём")
		return
	}
	typ := r.FormValue("type")
	if mailboxTypeNames[typ] == "" {
		respondError(w, http.StatusBadRequest, "неизвестный тип ящика")
		return
	}
	if typ != db.MailboxPerson && c.UserID != 0 {
		// Почта такого ящика — чья-то личная.
		respondError(w, http.StatusBadRequest, "это личный адрес пользователя — сменить тип можно только у ящика со своей учёткой")
		return
	}
	f, err := s.cardFromForm(r, c.OrgID, c.MailboxID, typ)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	err = s.database.SaveStaffCard(c.MailboxID, f)
	if err == nil && typ != c.Type {
		err = s.database.SetMailboxType(c.MailboxID, typ)
	}
	if err != nil {
		log.Printf("save staff card: %v", err)
		respondError(w, http.StatusInternalServerError, "save failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), c.OrgID, "staff.card", "mailbox", c.MailboxID, c.Address)
	respondJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

// HandleAdminCreateResource creates a shared mailbox, a room or a piece of
// equipment. Its account has no password, so nobody signs in to it; people
// get their mailboxes from the directory or on the domains page.
func (s *Server) HandleAdminCreateResource(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	typ := r.FormValue("type")
	if mailboxTypeNames[typ] == "" || typ == db.MailboxPerson {
		respondError(w, http.StatusBadRequest, "выберите: общий ящик, переговорка или оборудование")
		return
	}
	domainID, err := strconv.ParseInt(r.FormValue("domain_id"), 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid domain")
		return
	}
	d, ok := s.adminDomain(w, r, domainID)
	if !ok {
		return
	}
	if d.OrganizationID != orgID || !d.Verified {
		respondError(w, http.StatusBadRequest, "нужен подтверждённый домен этой организации")
		return
	}
	local := strings.ToLower(strings.TrimSpace(r.FormValue("local_part")))
	if local == "" || strings.ContainsAny(local, "@ \t<>\"") || len(local) > 64 {
		respondError(w, http.StatusBadRequest, "недопустимое имя ящика")
		return
	}
	f, err := s.cardFromForm(r, orgID, 0, typ)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if f.FullName == "" {
		respondError(w, http.StatusBadRequest, "укажите название")
		return
	}
	address := local + "@" + d.Domain
	mb := &models.Mailbox{UserID: d.UserID, DomainID: d.ID, LocalPart: local, Enabled: true}
	if err := s.database.CreateMailbox(mb); err != nil {
		respondError(w, http.StatusConflict, "такой адрес уже есть")
		return
	}
	_, err = s.database.CreateMailboxPrincipal(mb.ID, address, "!") // matches no password
	if err == nil {
		err = s.database.SetMailboxType(mb.ID, typ)
	}
	if err == nil {
		err = s.database.SaveStaffCard(mb.ID, f)
	}
	if err != nil {
		_, _ = s.database.DeleteMailboxAndAccount(mb.ID)
		log.Printf("create resource: %v", err)
		respondError(w, http.StatusInternalServerError, "create failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), orgID, "staff.create_"+typ, "mailbox", mb.ID, address)
	respondJSON(w, http.StatusCreated, map[string]any{"id": mb.ID, "address": address})
}

// HandleAdminSetShowMobile: whether colleagues see mobile numbers.
func (s *Server) HandleAdminSetShowMobile(w http.ResponseWriter, r *http.Request) {
	orgID, ok := s.adminOrg(w, r)
	if !ok {
		return
	}
	show := r.FormValue("show") == "1"
	if err := s.database.SetOrgShowsMobile(orgID, show); err != nil {
		log.Printf("%v", err)
		respondError(w, http.StatusInternalServerError, "save failed")
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), orgID, "staff.show_mobile", "organization", orgID, strconv.FormatBool(show))
	respondJSON(w, http.StatusOK, map[string]bool{"show": show})
}

// ── Photos ──

const (
	maxPhotoUpload = 2 << 20
	maxPhotoSide   = 2048
)

// readPhoto takes the uploaded picture and re-encodes it: what is stored is
// a plain JPEG without the camera's metadata (place, device).
func readPhoto(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPhotoUpload+64<<10)
	file, _, err := r.FormFile("photo")
	if err != nil {
		return nil, errors.New("нужен файл до 2 МБ")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxPhotoUpload+1))
	if err != nil || len(raw) > maxPhotoUpload {
		return nil, errors.New("нужен файл до 2 МБ")
	}
	// The size first: a tiny file can unpack into gigabytes.
	conf, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("нужна картинка JPEG или PNG")
	}
	if conf.Width > maxPhotoSide || conf.Height > maxPhotoSide {
		return nil, fmt.Errorf("картинка больше %d×%d", maxPhotoSide, maxPhotoSide)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("картинка не читается")
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 88}); err != nil {
		return nil, errors.New("картинка не читается")
	}
	return out.Bytes(), nil
}

func (s *Server) sendStaffPhoto(w http.ResponseWriter, mailboxID int64) {
	data, mime, err := s.database.GetStaffPhoto(mailboxID)
	if err != nil {
		log.Printf("%v", err)
		respondError(w, http.StatusInternalServerError, "internal")
		return
	}
	if len(data) == 0 {
		respondError(w, http.StatusNotFound, "no photo")
		return
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(data)
}

// changePhoto stores (POST) or removes (DELETE) a photo; false — answered
// with an error.
func (s *Server) changePhoto(w http.ResponseWriter, r *http.Request, mailboxID int64, source string) bool {
	var data []byte
	if r.Method != http.MethodDelete {
		var err error
		if data, err = readPhoto(w, r); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return false
		}
	}
	if err := s.database.SetStaffPhoto(mailboxID, data, "image/jpeg", source); err != nil {
		log.Printf("%v", err)
		respondError(w, http.StatusInternalServerError, "save failed")
		return false
	}
	return true
}

func (s *Server) HandleAdminStaffPhoto(w http.ResponseWriter, r *http.Request) {
	if c, ok := s.staffCard(w, r); ok {
		s.sendStaffPhoto(w, c.MailboxID)
	}
}

// HandleAdminSetStaffPhoto: the administrator's photo for a card they keep.
// On a directory card they may only remove what the person uploaded.
func (s *Server) HandleAdminSetStaffPhoto(w http.ResponseWriter, r *http.Request) {
	c, ok := s.staffCard(w, r)
	if !ok {
		return
	}
	if c.Managed && (r.Method != http.MethodDelete || c.PhotoSource == db.PhotoFromDirectory) {
		respondError(w, http.StatusForbidden, "карточку ведёт каталог — измените фото в нём")
		return
	}
	if !s.changePhoto(w, r, c.MailboxID, db.PhotoFromAdmin) {
		return
	}
	s.auditAdminOrg(r, s.GetUserFromContext(r.Context()), c.OrgID, "staff.photo", "mailbox", c.MailboxID, c.Address)
	respondJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

// ── The person's own card (settings page) ──

type ownCard struct {
	db.StaffCard
	MayPhoto   bool // no photo in the directory: the person adds their own
	ShowMobile bool
}

func (s *Server) ownCards(userID int64) []ownCard {
	cards, err := s.database.OwnStaffCards(userID)
	if err != nil {
		log.Printf("own cards of user %d: %v", userID, err)
		return nil
	}
	var out []ownCard
	for _, c := range cards {
		show, err := s.database.OrgShowsMobile(c.OrgID)
		if err != nil {
			log.Printf("own cards of user %d: %v", userID, err)
		}
		out = append(out, ownCard{StaffCard: c, MayPhoto: c.PhotoSource != db.PhotoFromDirectory, ShowMobile: show})
	}
	return out
}

// ownCard resolves {id} among the signed-in person's cards.
func (s *Server) ownCard(w http.ResponseWriter, r *http.Request) (*ownCard, bool) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	id, _ := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	for _, c := range s.ownCards(user.ID) {
		if c.MailboxID == id {
			return &c, true
		}
	}
	respondError(w, http.StatusNotFound, "card not found")
	return nil, false
}

func (s *Server) HandleOwnStaffPhoto(w http.ResponseWriter, r *http.Request) {
	if c, ok := s.ownCard(w, r); ok {
		s.sendStaffPhoto(w, c.MailboxID)
	}
}

func (s *Server) HandleSetOwnStaffPhoto(w http.ResponseWriter, r *http.Request) {
	c, ok := s.ownCard(w, r)
	if !ok {
		return
	}
	if !c.MayPhoto {
		respondError(w, http.StatusForbidden, "фото приходит из каталога компании — измените его там")
		return
	}
	if s.changePhoto(w, r, c.MailboxID, db.PhotoFromPerson) {
		respondJSON(w, http.StatusOK, map[string]bool{"saved": true})
	}
}

// ── Sender name ──

// withStaffName adds the name from the staff card to a bare From address. A
// name the sender gave stays. From has been checked by ParseSingleSender.
func (s *Server) withStaffName(userID int64, from string) string {
	addr := strings.TrimSpace(from)
	if i := strings.LastIndex(addr, "<"); i > 0 {
		return from // has its own name
	}
	addr = strings.Trim(addr, "<> ")
	name, err := s.database.StaffSenderName(userID, addr)
	if err != nil {
		log.Printf("sender name of user %d: %v", userID, err)
		return from
	}
	if name = plainName(name); name == "" {
		return from
	}
	return name + " <" + addr + ">"
}

// plainName drops what has a meaning in an address header: "Иванов, Иван"
// would otherwise read as two addresses.
func plainName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`()<>[]@,;:\"`, r) {
			return ' '
		}
		return r
	}, name)
	return strings.Join(strings.Fields(name), " ")
}
