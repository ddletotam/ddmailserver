package caldav

import (
	"strings"
	"testing"
)

const officeTask = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTODO\r\nUID:x\r\nDTSTART;VALUE=DATE:20261119\r\nDUE;VALUE=DATE:20261119\r\n" +
	"RRULE:FREQ=MONTHLY\r\nSTATUS:NEEDS-ACTION\r\nSUMMARY:за офис\r\nX-APPLE-SORT-ORDER:5\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"

func TestAdvanceRecurringTodoMonthlyDate(t *testing.T) {
	out, next, ok := AdvanceRecurringTodo(officeTask)
	if !ok || next.Format("20060102") != "20261219" {
		t.Fatalf("next %v ok %v", next, ok)
	}
	for _, want := range []string{"DTSTART;VALUE=DATE:20261219\r\n", "DUE;VALUE=DATE:20261219\r\n", "STATUS:NEEDS-ACTION", "X-APPLE-SORT-ORDER:5", "RRULE:FREQ=MONTHLY"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "COMPLETED:") || strings.Count(out, "STATUS:") != 1 {
		t.Fatalf("completion left:\n%s", out)
	}
}

func TestAdvanceRecurringTodoLocalTimeAndTimezoneRule(t *testing.T) {
	// The VTIMEZONE's RRULE is the zone's, not the task's: a one-off task.
	oneOff := "BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nDUE;TZID=Europe/Moscow:20261104T150000\r\nSUMMARY:x\r\nEND:VTODO\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:Europe/Moscow\r\nBEGIN:DAYLIGHT\r\nRRULE:FREQ=YEARLY;UNTIL=19840331T210000Z;BYMONTH=4\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\nEND:VCALENDAR\r\n"
	if _, _, ok := AdvanceRecurringTodo(oneOff); ok {
		t.Fatal("a time zone rule made the task recurring")
	}
	weekly := "BEGIN:VCALENDAR\r\nBEGIN:VTODO\r\nDTSTART;TZID=Europe/Moscow:20261104T150000\r\nDUE;TZID=Europe/Moscow:20261104T160000\r\n" +
		"RRULE:FREQ=WEEKLY\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	out, next, ok := AdvanceRecurringTodo(weekly)
	if !ok || !strings.Contains(out, "DTSTART;TZID=Europe/Moscow:20261111T150000") || !strings.Contains(out, "DUE;TZID=Europe/Moscow:20261111T160000") {
		t.Fatalf("weekly: %v %v\n%s", next, ok, out)
	}
	// A rule that is over: no next occurrence — the task just completes.
	over := strings.Replace(weekly, "RRULE:FREQ=WEEKLY", "RRULE:FREQ=WEEKLY;COUNT=1", 1)
	if _, _, ok := AdvanceRecurringTodo(over); ok {
		t.Fatal("advanced past the last occurrence")
	}
}
