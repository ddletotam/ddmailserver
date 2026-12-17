package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
	"github.com/gorilla/mux"
)

const weeklySeries = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n" +
	"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20260101T000000Z\r\n" +
	"DTSTART;TZID=Europe/Samara:20260108T120000\r\nDTEND;TZID=Europe/Samara:20260108T130000\r\n" +
	"RRULE:FREQ=WEEKLY;BYDAY=TH\r\nEXDATE;TZID=Europe/Samara:20260115T120000\r\n" +
	"SUMMARY:Sync\r\nDESCRIPTION:Agenda\r\nSEQUENCE:4\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT10M\r\nEND:VALARM\r\n" +
	"END:VEVENT\r\nEND:VCALENDAR\r\n"

func ptr[T any](v T) *T { return &v }

func samara(t *testing.T, v string) int64 {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Samara")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := time.ParseInLocation("2006-01-02 15:04", v, loc)
	if err != nil {
		t.Fatal(err)
	}
	return timeutil.ToMs(ts)
}

func mustContain(t *testing.T, data string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(data, w+"\r\n") {
			t.Errorf("missing %q in:\n%s", w, data)
		}
	}
}

func TestOverrideInstance(t *testing.T) {
	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	orig, moved := samara(t, "2026-01-22 12:00"), samara(t, "2026-01-23 15:00")
	req := &EventPatchRequest{RecurrenceID: orig, DTStart: &moved, DTEnd: ptr(moved + 3600_000),
		Summary: ptr("Sync"), Description: ptr("Agenda"), Location: ptr(""), AllDay: ptr(false)}
	out, err := overrideInstanceInICal(weeklySeries, req, now)
	if err != nil {
		t.Fatal(err)
	}
	master, override, _ := strings.Cut(out[strings.Index(out, "BEGIN:VEVENT"):], "END:VEVENT")
	mustContain(t, master, "DTSTART;TZID=Europe/Samara:20260108T120000", "RRULE:FREQ=WEEKLY;BYDAY=TH", "SEQUENCE:4")
	mustContain(t, override, "RECURRENCE-ID;TZID=Europe/Samara:20260122T120000",
		"DTSTART;TZID=Europe/Samara:20260123T150000", "DTEND;TZID=Europe/Samara:20260123T160000",
		"DESCRIPTION:Agenda", "SEQUENCE:5", "TRIGGER:-PT10M")
	for _, bad := range []string{"RRULE", "EXDATE", "LOCATION"} {
		if strings.Contains(override, bad) {
			t.Errorf("override carries %s", bad)
		}
	}

	// The same request again, then a second move from the new place: still one
	// override, still keyed by the original date.
	if out, err = overrideInstanceInICal(out, req, now); err != nil {
		t.Fatal(err)
	}
	again := samara(t, "2026-01-21 09:00")
	out, err = overrideInstanceInICal(out, &EventPatchRequest{RecurrenceID: moved, DTStart: &again, DTEnd: ptr(again + 1800_000)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "BEGIN:VEVENT"); n != 2 {
		t.Fatalf("want 2 VEVENTs, got %d", n)
	}
	mustContain(t, out, "RECURRENCE-ID;TZID=Europe/Samara:20260122T120000",
		"DTSTART;TZID=Europe/Samara:20260121T090000", "DTEND;TZID=Europe/Samara:20260121T093000")

	if _, err := overrideInstanceInICal(weeklySeries, &EventPatchRequest{RecurrenceID: samara(t, "2026-01-01 12:00")}, now); err != errNoSuchInstance {
		t.Errorf("date before the series: %v", err)
	}
}

func TestOverrideInstanceAllDay(t *testing.T) {
	series := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:d\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART;VALUE=DATE:20260105\r\nDTEND;VALUE=DATE:20260106\r\nRRULE:FREQ=WEEKLY\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	day := func(d int) int64 { return timeutil.ToMs(time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC)) }
	out, err := overrideInstanceInICal(series, &EventPatchRequest{RecurrenceID: day(12), DTStart: ptr(day(14)), DTEnd: ptr(day(15))}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "RECURRENCE-ID;VALUE=DATE:20260112", "DTSTART;VALUE=DATE:20260114", "DTEND;VALUE=DATE:20260115")
}

// Through the handlers: the moved instance is served at its new time, the series
// skips the old one, and the whole resource is queued for the source.
func TestDesktopMoveSingleInstance(t *testing.T) {
	e := newOrgEnv(t)
	u, _ := e.person("cal", e.domA)
	other, _ := e.person("cal2", e.domA)
	src := &models.CalendarSource{UserID: u.ID, Name: "t", SourceType: "caldav", CalDAVURL: "https://cal.invalid/", IdentityEmail: "cal@" + e.domA.Domain}
	if err := e.db.CreateCalendarSource(src); err != nil {
		t.Fatal(err)
	}
	cal := &models.Calendar{SourceID: src.ID, UserID: u.ID, Name: "t", RemoteID: "/c/", CanWrite: true, ReverseSync: true, Enabled: true}
	if err := e.db.CreateCalendar(cal); err != nil {
		t.Fatal(err)
	}
	start := samara(t, "2026-01-08 12:00")
	ev := &models.CalendarEvent{CalendarID: cal.ID, UID: "weekly", RemoteID: "/c/weekly.ics", ICalData: weeklySeries,
		Summary: "Sync", Description: "Agenda", DTStart: start, DTEnd: ptr(start + 3600_000), RRule: "FREQ=WEEKLY;BYDAY=TH"}
	if err := e.db.CreateCalendarEvent(ev); err != nil {
		t.Fatal(err)
	}

	orig, moved := samara(t, "2026-01-22 12:00"), samara(t, "2026-01-23 15:00")
	patch := func(who *models.User) int {
		b, _ := json.Marshal(map[string]any{"scope": "single", "recurrence_id": orig, "dtstart": moved, "dtend": moved + 3600_000})
		r := httptest.NewRequest("PATCH", "/x", bytes.NewReader(b))
		w := httptest.NewRecorder()
		e.srv.HandleDesktopEventPatch(w, mux.SetURLVars(withUser(r, who), map[string]string{"id": fmt.Sprint(ev.ID)}))
		return w.Code
	}
	if code := patch(other); code != http.StatusNotFound {
		t.Fatalf("someone else's event: %d", code)
	}
	if code := patch(u); code != http.StatusOK {
		t.Fatalf("patch: %d", code)
	}

	r := httptest.NewRequest("GET", fmt.Sprintf("/x?from=%d&to=%d", samara(t, "2026-01-19 00:00"), samara(t, "2026-01-26 00:00")), nil)
	w := httptest.NewRecorder()
	e.srv.HandleDesktopCalendarEvents(w, withUser(r, u))
	var got []DesktopCalendarEvent
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var sawMoved, skipsOld bool
	for _, g := range got {
		if g.RecurrenceID != "" {
			sawMoved = g.DTStart == moved && g.Description == "Agenda"
			continue
		}
		if g.DTStart != start {
			t.Errorf("series start changed: %d", g.DTStart)
		}
		for _, x := range g.ExDates {
			skipsOld = skipsOld || x == orig
		}
	}
	if !sawMoved || !skipsOld {
		t.Fatalf("moved shown=%v, old skipped=%v: %s", sawMoved, skipsOld, w.Body)
	}

	q, err := e.db.GetPendingCalendarEventSync(src.ID, 10)
	if err != nil || len(q) != 1 || q[0].Operation != "update" || !strings.Contains(q[0].ICalData, "RECURRENCE-ID") {
		t.Fatalf("reverse sync queue: %+v, %v", q, err)
	}
}

func TestIsGuest(t *testing.T) {
	cal := &models.Calendar{IdentityEmail: "Me@example.org"}
	self := selfInCalendar(map[string]bool{"alias@example.org": true}, cal, &models.CalendarSource{CalDAVUsername: "login@example.org"})
	guests := func(emails ...string) (out []*models.CalendarAttendee) {
		for _, e := range emails {
			out = append(out, &models.CalendarAttendee{Email: e})
		}
		return
	}
	for _, c := range []struct {
		name, organizer string
		attendees       []*models.CalendarAttendee
		want            bool
	}{
		{"no organizer", "", nil, false},
		{"mine by identity", "me@example.org", guests("boss@example.org"), false},
		{"mine by alias", "ALIAS@example.org", guests("alias@example.org"), false},
		{"guest by login", "boss@example.org", guests("boss@example.org", "Login@example.org"), true},
		{"group calendar address", "x@group.example.org", guests("boss@example.org"), false},
	} {
		if got := self.isGuest(c.organizer, c.attendees); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestDesktopGuestCannotMove(t *testing.T) {
	e := newOrgEnv(t)
	u, _ := e.person("guest", e.domA)
	src := &models.CalendarSource{UserID: u.ID, Name: "t", SourceType: "caldav", CalDAVURL: "https://caldav.yandex.ru/c/",
		CalDAVUsername: "login@example.org", IdentityEmail: "guest@" + e.domA.Domain}
	if err := e.db.CreateCalendarSource(src); err != nil {
		t.Fatal(err)
	}
	cal := &models.Calendar{SourceID: src.ID, UserID: u.ID, Name: "t", RemoteID: "/c/", CanWrite: true, ReverseSync: true, Enabled: true}
	if err := e.db.CreateCalendar(cal); err != nil {
		t.Fatal(err)
	}
	start := samara(t, "2026-01-08 12:00")
	ev := &models.CalendarEvent{CalendarID: cal.ID, UID: "weekly", ICalData: weeklySeries, Summary: "Sync",
		OrganizerEmail: "boss@example.org", DTStart: start, DTEnd: ptr(start + 3600_000), RRule: "FREQ=WEEKLY;BYDAY=TH"}
	if err := e.db.CreateCalendarEvent(ev); err != nil {
		t.Fatal(err)
	}
	if err := e.db.CreateCalendarAttendee(&models.CalendarAttendee{EventID: ev.ID, Email: "login@example.org", PartStat: "ACCEPTED"}); err != nil {
		t.Fatal(err)
	}
	patch := func(body map[string]any) (int, string) {
		b, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		e.srv.HandleDesktopEventPatch(w, mux.SetURLVars(withUser(httptest.NewRequest("PATCH", "/x", bytes.NewReader(b)), u), map[string]string{"id": fmt.Sprint(ev.ID)}))
		return w.Code, w.Body.String()
	}
	orig := samara(t, "2026-01-22 12:00")
	for _, body := range []map[string]any{
		{"scope": "single", "recurrence_id": orig, "dtstart": orig + 3600_000},
		{"scope": "future", "recurrence_id": orig, "dtstart": orig + 3600_000},
		{"scope": "all", "dtstart": start + 3600_000},
	} {
		if code, msg := patch(body); code != http.StatusForbidden || !strings.Contains(msg, errGuestMove) {
			t.Errorf("%v: %d %s", body["scope"], code, msg)
		}
	}
	if q, err := e.db.GetPendingCalendarEventSync(src.ID, 10); err != nil || len(q) != 0 {
		t.Errorf("refused moves were queued: %v, %v", q, err)
	}
	// The card sends the times along with any other edit.
	if code, msg := patch(map[string]any{"scope": "all", "description": "note", "dtstart": start, "dtend": start + 3600_000, "all_day": false}); code != http.StatusOK {
		t.Errorf("edit without a move: %d %s", code, msg)
	}
	w := httptest.NewRecorder()
	e.srv.HandleDesktopCalendarEvents(w, withUser(httptest.NewRequest("GET", fmt.Sprintf("/x?from=%d&to=%d", start, start+86400_000), nil), u))
	var got []DesktopCalendarEvent
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 1 || got[0].Movable || !got[0].Editable {
		t.Errorf("listing: %s", w.Body)
	}

	// Other sources are not known to lose the change, so nothing is refused.
	src.CalDAVURL = "https://cal.invalid/"
	if err := e.db.UpdateCalendarSource(src); err != nil {
		t.Fatal(err)
	}
	if code, msg := patch(map[string]any{"scope": "single", "recurrence_id": orig, "dtstart": orig + 3600_000}); code != http.StatusOK {
		t.Errorf("guest move outside Yandex: %d %s", code, msg)
	}
}
