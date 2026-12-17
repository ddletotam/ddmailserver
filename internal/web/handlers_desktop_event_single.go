package web

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
	"github.com/emersion/go-ical"
)

// errNoSuchInstance: recurrence_id does not point into the series.
var errNoSuchInstance = errors.New("recurrence_id is not an instance of this event")

// applyEditSingle edits one instance of a series. CalDAV keeps a series as one
// resource, so the edit is an override VEVENT (same UID + RECURRENCE-ID) inside
// the master's ical_data. The master VEVENT and the row's indexed fields, which
// describe the master, stay as they are.
func (s *Server) applyEditSingle(event *models.CalendarEvent, req *EventPatchRequest) error {
	newICal, err := overrideInstanceInICal(event.ICalData, req, time.Now().UTC())
	if err != nil {
		return err
	}
	event.ICalData = newICal
	if event.RecurrenceID != "" {
		// The row itself is one instance (an invitation to a single date of
		// somebody's series), so its fields describe what was just edited.
		applyFieldsToModel(event, req)
	}
	event.LocalModified = true
	return s.database.UpdateCalendarEvent(event)
}

// overrideInstanceInICal writes the request onto the instance req.RecurrenceID,
// creating its override VEVENT when there is none yet.
//
// RecurrenceID is where the client SEES the instance: the original start for an
// untouched one, the current start for one that was moved before. Both forms are
// accepted, which also makes a repeated request land on the same override.
func overrideInstanceInICal(icalData string, req *EventPatchRequest, now time.Time) (string, error) {
	cal, err := ical.NewDecoder(strings.NewReader(icalData)).Decode()
	if err != nil {
		return "", fmt.Errorf("parse event: %w", err)
	}

	var master, byStart, byID *ical.Component
	for _, comp := range cal.Children {
		if comp.Name != ical.CompEvent {
			continue
		}
		rid := comp.Props.Get(ical.PropRecurrenceID)
		if rid == nil {
			if master == nil {
				master = comp
			}
			continue
		}
		if propIsAt(comp.Props.Get(ical.PropDateTimeStart), req.RecurrenceID) {
			byStart = comp
		}
		if propIsAt(rid, req.RecurrenceID) {
			byID = comp
		}
	}

	target := byStart
	if target == nil {
		target = byID
	}
	if target == nil {
		if master == nil {
			return "", errNoSuchInstance
		}
		if target, err = newOverride(master, req.RecurrenceID); err != nil {
			return "", err
		}
		cal.Children = append(cal.Children, target)
	}

	setTextIfChanged(target, ical.PropSummary, req.Summary)
	setTextIfChanged(target, ical.PropDescription, req.Description)
	setTextIfChanged(target, ical.PropLocation, req.Location)

	start := target.Props.Get(ical.PropDateTimeStart)
	if start == nil {
		return "", errNoSuchInstance
	}
	allDay := isDateProp(start)
	if req.AllDay != nil {
		allDay = *req.AllDay
	}
	loc := propZone(start)
	if req.DTEnd != nil {
		// DTEND and DURATION are mutually exclusive (RFC 5545 §3.6.1).
		target.Props.Del(ical.PropDateTimeEnd)
		target.Props.Del(ical.PropDuration)
		if *req.DTEnd != 0 {
			target.Props.Set(instantProp(ical.PropDateTimeEnd, *req.DTEnd, allDay, loc))
		}
	}
	if req.DTStart != nil {
		target.Props.Set(instantProp(ical.PropDateTimeStart, *req.DTStart, allDay, loc))
	}

	seq := 0
	if p := target.Props.Get(ical.PropSequence); p != nil {
		seq, _ = strconv.Atoi(p.Value)
	}
	seqProp := ical.NewProp(ical.PropSequence)
	seqProp.Value = strconv.Itoa(seq + 1)
	target.Props.Set(seqProp)
	target.Props.SetDateTime(ical.PropDateTimeStamp, now)
	target.Props.SetDateTime(ical.PropLastModified, now)

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return "", fmt.Errorf("encode event: %w", err)
	}
	return buf.String(), nil
}

// newOverride copies the master into an override for the instance that starts
// at `at`: everything but the recurrence rules, with DTSTART/DTEND on that date.
func newOverride(master *ical.Component, at int64) (*ical.Component, error) {
	mStart := master.Props.Get(ical.PropDateTimeStart)
	if mStart == nil {
		return nil, errNoSuchInstance
	}
	loc := propZone(mStart)
	first, err := mStart.DateTime(loc)
	if err != nil {
		return nil, fmt.Errorf("parse DTSTART: %w", err)
	}
	if at < timeutil.ToMs(first) {
		return nil, errNoSuchInstance
	}

	o := ical.NewComponent(ical.CompEvent)
	for name, props := range master.Props {
		switch name {
		case ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates, "EXRULE":
			continue
		}
		for _, p := range props {
			cp := ical.Prop{Name: p.Name, Value: p.Value, Params: make(ical.Params, len(p.Params))}
			for k, v := range p.Params {
				cp.Params[k] = append([]string(nil), v...)
			}
			o.Props[name] = append(o.Props[name], cp)
		}
	}
	// Alarms are only read from here on, so sharing them is safe.
	o.Children = append(o.Children, master.Children...)

	// RECURRENCE-ID must have the same value type and zone as the master's
	// DTSTART, or servers do not recognise the instance.
	allDay := isDateProp(mStart)
	o.Props.Set(instantProp(ical.PropRecurrenceID, at, allDay, loc))
	o.Props.Set(instantProp(ical.PropDateTimeStart, at, allDay, loc))
	if p := master.Props.Get(ical.PropDateTimeEnd); p != nil {
		end, err := p.DateTime(propZone(p))
		if err != nil {
			return nil, fmt.Errorf("parse DTEND: %w", err)
		}
		o.Props.Set(instantProp(ical.PropDateTimeEnd, at+timeutil.ToMs(end)-timeutil.ToMs(first), allDay, propZone(p)))
	}
	return o, nil
}

func isDateProp(p *ical.Prop) bool {
	return p.ValueType() == ical.ValueDate || len(p.Value) == len("20060102")
}

// propZone is the zone a date-time is written in; UTC when there is none or the
// host does not know it.
func propZone(p *ical.Prop) *time.Location {
	if tzid := p.Params.Get(ical.ParamTimezoneID); tzid != "" {
		if loc, err := time.LoadLocation(tzid); err == nil {
			return loc
		}
	}
	return time.UTC
}

func propIsAt(p *ical.Prop, ms int64) bool {
	if p == nil {
		return false
	}
	t, err := p.DateTime(nil)
	return err == nil && timeutil.ToMs(t) == ms
}

func instantProp(name string, ms int64, allDay bool, loc *time.Location) *ical.Prop {
	p := ical.NewProp(name)
	if allDay {
		p.SetDate(timeutil.FromMs(ms)) // all-day instants are midnight UTC
	} else {
		p.SetDateTime(timeutil.FromMs(ms).In(loc))
	}
	return p
}

// setTextIfChanged leaves an unchanged property alone, parameters included.
func setTextIfChanged(c *ical.Component, name string, v *string) {
	if v == nil {
		return
	}
	cur := ""
	if p := c.Props.Get(name); p != nil {
		cur, _ = p.Text()
	}
	if cur != *v {
		c.Props.SetText(name, *v)
	}
}
