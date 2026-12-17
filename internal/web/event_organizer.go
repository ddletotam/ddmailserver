package web

import (
	"net/url"
	"strings"

	"github.com/ddletotam/ddmailserver/internal/models"
)

// errGuestMove is shown to the user as is.
const errGuestMove = "Яндекс не сохраняет перенос чужой встречи из других программ. Перенесите её в Яндекс Календаре"

// dropsGuestMoves names the sources that lose a guest's change of time. Yandex
// answers such a PUT with success and keeps the old time, although its own web
// calendar lets the same guest move the meeting; a move in one's own series is
// kept (both checked 2026-12-17). Nothing of the kind is known about others.
func dropsGuestMoves(src *models.CalendarSource) bool {
	if src == nil || src.SourceType != "caldav" {
		return false
	}
	u, err := url.Parse(src.CalDAVURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "caldav.yandex.ru" || host == "caldav.yandex.com"
}

// eventSelf is every address the user goes by in one calendar.
type eventSelf map[string]bool

// selfInCalendar adds the calendar's own addresses (its login and identity) to
// the user's mail identities: the account behind a CalDAV source need not be
// connected as mail.
func selfInCalendar(identities map[string]bool, cal *models.Calendar, src *models.CalendarSource) eventSelf {
	self := make(eventSelf, len(identities)+2)
	for a := range identities {
		self[a] = true
	}
	self[strings.ToLower(cal.IdentityEmail)] = true
	if src != nil {
		self[strings.ToLower(src.CalDAVUsername)] = true
	}
	delete(self, "")
	return self
}

// isGuest reports whether somebody else organizes the event and the user is
// invited to it. An organizer that is not us proves nothing by itself: it may
// be the address of a group calendar.
func (self eventSelf) isGuest(organizer string, attendees []*models.CalendarAttendee) bool {
	organizer = strings.ToLower(strings.TrimSpace(organizer))
	if organizer == "" || self[organizer] {
		return false
	}
	for _, a := range attendees {
		if self[strings.ToLower(strings.TrimSpace(a.Email))] {
			return true
		}
	}
	return false
}

// changesTime reports whether the edit moves or resizes the event. The card
// always sends the times, so for a whole event they are compared; a single
// instance or a tail of the series is only ever sent in order to move it.
func (req *EventPatchRequest) changesTime(e *models.CalendarEvent, scope string) bool {
	if scope != "all" {
		return req.DTStart != nil || req.DTEnd != nil
	}
	if req.DTStart != nil && *req.DTStart != e.DTStart {
		return true
	}
	if req.AllDay != nil && *req.AllDay != e.AllDay {
		return true
	}
	if req.DTEnd != nil {
		end := int64(0)
		if e.DTEnd != nil {
			end = *e.DTEnd
		}
		return *req.DTEnd != end
	}
	return false
}
