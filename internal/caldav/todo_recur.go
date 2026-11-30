package caldav

import (
	"strings"
	"time"

	"github.com/teambition/rrule-go"
)

// AdvanceRecurringTodo is what ticking a recurring task means (RFC 5545
// §3.8.5.3, and what Apple Reminders does): the task moves to its next
// occurrence and stays to be done — not the whole series marked complete,
// which is how recurring tasks «stopped repeating» (owner, 2026-11-30).
//
// DTSTART (or DUE when there is no DTSTART) anchors the rule; DTSTART and DUE
// both move by the step to the occurrence after the current one, written in
// their own form (date, local time with TZID, or UTC). The completion
// properties are cleared. ok is false when the task does not recur or the
// rule has no occurrence left — then it is simply completed.
//
// Line-level, like SetTodoCompletion: properties we do not model survive.
func AdvanceRecurringTodo(icalData string) (string, time.Time, bool) {
	todo := todoLines(icalData)
	rule, start, due := "", todo["DTSTART"], todo["DUE"]
	if r, ok := todo["RRULE"]; ok {
		rule = r.value
	}
	if rule == "" {
		return icalData, time.Time{}, false
	}
	anchor := start
	if anchor.raw == "" {
		anchor = due
	}
	at, ok := anchor.time()
	if !ok {
		return icalData, time.Time{}, false
	}
	opt, err := rrule.StrToROption(rule)
	if err != nil {
		return icalData, time.Time{}, false
	}
	opt.Dtstart = at
	r, err := rrule.NewRRule(*opt)
	if err != nil {
		return icalData, time.Time{}, false
	}
	next := r.After(at, false)
	if next.IsZero() {
		return icalData, time.Time{}, false
	}
	step := next.Sub(at)
	if anchor.date { // whole days: keep the calendar date exact across DST
		step = time.Duration(int(next.Sub(at).Hours()+12)/24) * 24 * time.Hour
	}

	lines := strings.Split(icalData, "\n")
	inTodo := false
	for i, line := range lines {
		upper := strings.ToUpper(strings.TrimRight(line, "\r"))
		switch {
		case strings.HasPrefix(upper, "BEGIN:VTODO"):
			inTodo = true
			continue
		case strings.HasPrefix(upper, "END:VTODO"):
			inTodo = false
			continue
		}
		if !inTodo {
			continue
		}
		for _, p := range []dateProp{start, due} {
			if p.raw != "" && strings.TrimRight(line, "\r") == p.raw {
				lines[i] = p.shifted(step) + crOf(line)
			}
		}
	}
	out := SetTodoCompletion(strings.Join(lines, "\n"), false, 0)
	nextDue := next
	if due.raw != "" && start.raw != "" {
		if d, ok := due.time(); ok {
			nextDue = d.Add(step)
		}
	}
	return out, nextDue, true
}

func crOf(line string) string {
	if strings.HasSuffix(line, "\r") {
		return "\r"
	}
	return ""
}

// dateProp is a DTSTART/DUE content line of the VTODO.
type dateProp struct {
	raw   string // the line as it is (without \r)
	name  string // DTSTART, DUE
	tzid  string
	date  bool // VALUE=DATE
	value string
}

func (p dateProp) time() (time.Time, bool) {
	loc := time.UTC
	if p.tzid != "" {
		if l, err := time.LoadLocation(p.tzid); err == nil {
			loc = l
		}
	}
	for _, layout := range []string{"20060102T150405Z", "20060102T150405", "20060102"} {
		if t, err := time.ParseInLocation(layout, p.value, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// shifted is the same line moved by step, in the same form.
func (p dateProp) shifted(step time.Duration) string {
	t, ok := p.time()
	if !ok {
		return p.raw
	}
	t = t.Add(step)
	var v string
	switch {
	case p.date:
		v = t.Format("20060102")
	case strings.HasSuffix(p.value, "Z"):
		v = t.UTC().Format("20060102T150405Z")
	default:
		v = t.Format("20060102T150405")
	}
	head, _, _ := strings.Cut(p.raw, ":")
	return head + ":" + v
}


// todoLines collects DTSTART, DUE and RRULE of the first VTODO (not of a
// VTIMEZONE: its RRULE is the time zone's, not the task's).
func todoLines(icalData string) map[string]dateProp {
	out := map[string]dateProp{}
	inTodo, depth := false, 0
	for _, line := range strings.Split(icalData, "\n") {
		l := strings.TrimRight(line, "\r")
		upper := strings.ToUpper(l)
		switch {
		case strings.HasPrefix(upper, "BEGIN:VTODO"):
			inTodo, depth = true, 0
			continue
		case strings.HasPrefix(upper, "END:VTODO"):
			return out
		case inTodo && strings.HasPrefix(upper, "BEGIN:"):
			depth++ // VALARM inside the task
			continue
		case inTodo && strings.HasPrefix(upper, "END:"):
			depth--
			continue
		}
		if !inTodo || depth > 0 {
			continue
		}
		head, value, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		parts := strings.Split(head, ";")
		name := strings.ToUpper(parts[0])
		if name != "DTSTART" && name != "DUE" && name != "RRULE" {
			continue
		}
		p := dateProp{raw: l, name: name, value: strings.TrimSpace(value)}
		for _, param := range parts[1:] {
			k, v, _ := strings.Cut(param, "=")
			switch strings.ToUpper(k) {
			case "TZID":
				p.tzid = strings.Trim(v, `"`)
			case "VALUE":
				p.date = strings.EqualFold(v, "DATE")
			}
		}
		if _, seen := out[name]; !seen {
			out[name] = p
		}
	}
	return out
}
