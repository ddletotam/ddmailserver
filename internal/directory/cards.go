package directory

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/db"
)

// maxPhoto: AD keeps thumbnailPhoto under 100 KB; jpegPhoto has no limit.
const maxPhoto = 512 * 1024

// syncCards copies names, job titles, phones, managers and photos from the
// directory to the cards (docs/corporate-plan.md, stage 2). It runs after
// everyone has a mailbox: a manager is a link to another card. The log gets
// the names of the changed fields, never the personal data itself.
func (s *Service) syncCards(orgID int64, entries []Entry, added, updated map[string]bool, note func(string, ...any)) error {
	staff, err := s.db.ListStaff(orgID)
	if err != nil {
		return err
	}
	mailboxes := map[string]int64{} // GUID → mailbox
	for _, m := range staff {
		if m.MailboxID != 0 {
			mailboxes[m.GUID] = m.MailboxID
		}
	}
	byDN := map[string]int64{}
	for _, e := range entries {
		if id := mailboxes[e.GUID]; e.GUID != "" && id != 0 {
			byDN[normDN(e.DN)] = id
		}
	}
	list, err := s.db.ListStaffCards(orgID)
	if err != nil {
		return err
	}
	cards := map[int64]*db.StaffCard{}
	for i := range list {
		cards[list[i].MailboxID] = &list[i]
	}

	for _, e := range entries {
		id := mailboxes[e.GUID]
		card := cards[id]
		if e.GUID == "" || card == nil {
			continue
		}
		want := card.CardFields // capacity, floor, description are not the directory's
		want.FullName, want.JobTitle, want.Department = e.Name, e.JobTitle, e.Department
		want.Phone, want.Mobile = e.Phone, e.Mobile
		want.ManagerID = 0
		if e.ManagerDN != "" {
			// A manager outside the staff filter has no card to link to.
			want.ManagerID = byDN[normDN(e.ManagerDN)]
		}
		changed := changedFields(card.CardFields, want)
		if len(changed) > 0 {
			if err := s.db.SaveStaffCard(id, want); err != nil {
				return err
			}
		}

		photo, mime := e.Photo, ""
		if len(photo) > 0 {
			mime = http.DetectContentType(photo)
			if len(photo) > maxPhoto || (mime != "image/jpeg" && mime != "image/png") {
				note("! %s: фото в каталоге не подходит (нужен JPEG или PNG до %d КБ) — пропущено", card.Address, maxPhoto/1024)
				photo = nil
			}
		}
		switch {
		case len(photo) > 0 && db.PhotoHash(photo) != card.PhotoHash,
			len(photo) > 0 && card.PhotoSource != db.PhotoFromDirectory:
			if err := s.db.SetStaffPhoto(id, photo, mime, db.PhotoFromDirectory); err != nil {
				return err
			}
			changed = append(changed, "фото")
		case len(e.Photo) == 0 && card.PhotoSource == db.PhotoFromDirectory:
			// Gone from the directory; a photo the person added stays.
			if err := s.db.SetStaffPhoto(id, nil, "", ""); err != nil {
				return err
			}
			changed = append(changed, "фото")
		}
		if len(changed) > 0 && !added[e.GUID] {
			updated[e.GUID] = true
			note("~ %s: карточка — %s", card.Address, strings.Join(changed, ", "))
		}
	}
	return nil
}

func changedFields(was, now db.CardFields) []string {
	var out []string
	for _, f := range []struct {
		name     string
		was, now string
	}{
		{"ФИО", was.FullName, now.FullName},
		{"должность", was.JobTitle, now.JobTitle},
		{"отдел", was.Department, now.Department},
		{"телефон", was.Phone, now.Phone},
		{"мобильный", was.Mobile, now.Mobile},
		{"руководитель", fmt.Sprint(was.ManagerID), fmt.Sprint(now.ManagerID)},
	} {
		if f.was != f.now {
			out = append(out, f.name)
		}
	}
	return out
}
