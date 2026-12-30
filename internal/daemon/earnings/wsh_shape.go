// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"encoding/json"
	"fmt"
	"time"
)

// wshAnswerShape counts what one WSH answer carried. An empty list and a list
// of past events both read no_date_published; only the counts tell them apart.
// It holds no symbol, date or other event content.
type wshAnswerShape struct {
	readable bool // the answer is one of the two known envelopes
	events   int

	// By event type: named as an earnings date, named as another type, or
	// without a type, which the parser accepts as an earnings date.
	earnings, otherType, untyped int

	// Earnings events the parser rejects.
	unparsed int

	// Parsed earnings events, before today and from today on.
	past, upcoming int

	// Upcoming events by what WSH says of the date. unstated carries no
	// status at all.
	confirmed, projected, unstated int
}

// measureWSHAnswer counts body's events with the parser's own rules. Unlike
// the parser it goes on past an event it cannot read, and it decides nothing.
func measureWSHAnswer(body []byte, now time.Time) wshAnswerShape {
	events, err := decodeWSHEarningsEvents(body)
	if err != nil {
		return wshAnswerShape{}
	}
	shape := wshAnswerShape{readable: true, events: len(events)}
	today := calendarDate(now)
	for _, raw := range events {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			shape.unparsed++
			continue
		}
		named, other := false, false
		for _, key := range []string{"event_type", "event_code"} {
			if value, _, err := optionalWSHString(fields, key); err == nil && value != "" {
				named = true
				other = other || !isWSHEarningsEventType(value)
			}
		}
		switch {
		case other:
			shape.otherType++
			continue
		case named:
			shape.earnings++
		default:
			shape.untyped++
		}
		event, err := decodeWSHEarningsEvent(raw)
		switch {
		case err != nil:
			shape.unparsed++
			continue
		case event.Date < today:
			shape.past++
			continue
		}
		shape.upcoming++
		switch {
		case event.Estimated:
			shape.projected++
		case event.Confirmed:
			shape.confirmed++
		default:
			shape.unstated++
		}
	}
	return shape
}

func (s wshAnswerShape) String() string {
	return fmt.Sprintf("readable=%t events=%d earnings=%d other_type=%d untyped=%d unparsed=%d past=%d upcoming=%d confirmed=%d projected=%d unstated=%d",
		s.readable, s.events, s.earnings, s.otherType, s.untyped, s.unparsed, s.past, s.upcoming, s.confirmed, s.projected, s.unstated)
}
