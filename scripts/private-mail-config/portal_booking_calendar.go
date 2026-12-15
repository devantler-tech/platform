package main

import (
	"context"
	"reflect"
	"time"
)

const calendarCapability = "urn:ietf:params:jmap:calendars"
const bookingFreeBusyRight = "mayReadFreeBusy"

// Stalwart reports this past period as unavailable only while the caller can
// read the principal's availability. It has no appointment or event behind it.
const bookingAccessProofStart = "2026-01-19T02:00:00Z"
const bookingAccessProofDuration = 15 * time.Minute

// The same Copenhagen working hours apply each week. Existing mailbox hours
// are either identical or left to the account owner. The recovery server is
// local to bootstrap, so no other account client can edit during initialization.
func (m management) reconcileBookingWorkingHours(ctx context.Context, owner string) error {
	if !jmapIDPattern.MatchString(owner) {
		return errConfiguration
	}
	desired := map[string]any{
		"enable": true, "timeZone": "Europe/Copenhagen",
		"slots": map[string]any{
			"0": map[string]any{
				"days":  map[string]any{"monday": true, "tuesday": true, "wednesday": true, "thursday": true, "friday": true},
				"start": "16:30", "end": "21:00",
			},
			"1": map[string]any{
				"days":  map[string]any{"saturday": true, "sunday": true},
				"start": "09:00", "end": "21:00",
			},
		},
	}
	before, err := m.bookingWorkingHours(ctx, owner)
	if err != nil || reflect.DeepEqual(before, desired) {
		return err
	}
	empty := map[string]any{"enable": false, "timeZone": nil, "slots": map[string]any{}}
	if !reflect.DeepEqual(before, empty) {
		return errConfiguration
	}
	updated, err := m.call(ctx, "CalendarSettings", "set", map[string]any{
		"accountId": owner,
		"update":    map[string]any{"singleton": map[string]any{"workingHours": desired}},
	})
	if err != nil || updated["accountId"] != owner || updated["notUpdated"] != nil ||
		!reflect.DeepEqual(updated["updated"], map[string]any{"singleton": nil}) {
		return errConfiguration
	}
	after, err := m.bookingWorkingHours(ctx, owner)
	if err != nil || !reflect.DeepEqual(after, desired) {
		return errConfiguration
	}
	return nil
}

func (m management) bookingWorkingHours(ctx context.Context, owner string) (any, error) {
	response, err := m.call(ctx, "CalendarSettings", "get", map[string]any{
		"accountId": owner, "ids": []string{"singleton"}, "properties": []string{"workingHours"},
	})
	if err != nil || response["accountId"] != owner {
		return nil, errConfiguration
	}
	list, err := bookingEnrollmentList(response)
	if err != nil || len(list) != 1 {
		return nil, errConfiguration
	}
	settings, ok := list[0].(map[string]any)
	if !ok || settings["id"] != "singleton" {
		return nil, errConfiguration
	}
	return settings["workingHours"], nil
}

// reconcileBookingAvailability patches only the booking principal's rights on
// the approved calendar. It leaves concurrent edits and unrelated shares alone.
func (m management) reconcileBookingAvailability(ctx context.Context, owner, booking, calendar string) error {
	state, present, err := m.bookingAvailability(ctx, owner, booking, calendar)
	if err != nil || present {
		return err
	}
	updated, err := m.callJMAP(ctx, "Calendar/set", calendarCapability, map[string]any{
		"accountId": owner, "ifInState": state,
		"update": map[string]any{
			calendar: map[string]any{"shareWith/" + booking: map[string]bool{bookingFreeBusyRight: true}},
		},
	})
	if err != nil {
		return err
	}
	changed, ok := updated["updated"].(map[string]any)
	_, changedCalendar := changed[calendar]
	if updated["accountId"] != owner || !ok || len(changed) != 1 || !changedCalendar || updated["notUpdated"] != nil {
		return errConfiguration
	}
	if _, confirmed, err := m.bookingAvailability(ctx, owner, booking, calendar); err != nil || !confirmed {
		return errConfiguration
	}
	return nil
}

func (m management) bookingAvailability(ctx context.Context, owner, booking, selected string) (state string, present bool, err error) {
	if !jmapIDPattern.MatchString(owner) || !jmapIDPattern.MatchString(booking) || !jmapIDPattern.MatchString(selected) || owner == booking {
		return "", false, errConfiguration
	}
	result, err := m.callJMAP(ctx, "Calendar/get", calendarCapability, map[string]any{
		"accountId": owner, "properties": []string{"id", "shareWith", "isSubscribed", "includeInAvailability"},
	})
	if err != nil {
		return "", false, err
	}
	state, hasState := result["state"].(string)
	list, hasList := result["list"].([]any)
	notFound, hasNotFound := result["notFound"].([]any)
	if result["accountId"] != owner || !hasState || state == "" || len(state) > 128 ||
		!hasList || !hasNotFound || len(notFound) != 0 {
		return "", false, errConfiguration
	}
	found := false
	for _, raw := range list {
		calendar, ok := raw.(map[string]any)
		id, hasID := calendar["id"].(string)
		shares, hasShares := calendar["shareWith"]
		if !ok || !hasID || !jmapIDPattern.MatchString(id) || !hasShares || id == selected && found {
			return "", false, errConfiguration
		}
		if id == selected {
			// The historical proof has no attendees. The owner's calendar
			// preferences must let it count without changing those preferences.
			if calendar["isSubscribed"] != true || calendar["includeInAvailability"] != "all" {
				return "", false, errConfiguration
			}
			found = true
		}
		if shares == nil {
			continue
		}
		acl, ok := shares.(map[string]any)
		if !ok {
			return "", false, errConfiguration
		}
		rights, granted := acl[booking]
		if !granted {
			continue
		}
		// An existing broader grant requires reconciliation by its owner. Do
		// not normalize it here or use a calendar with ambiguous access.
		if id != selected || !onlyBookingFreeBusy(rights) {
			return "", false, errConfiguration
		}
		present = true
	}
	if !found {
		return "", false, errConfiguration
	}
	return state, present, nil
}

func onlyBookingFreeBusy(value any) bool {
	rights, ok := value.(map[string]any)
	if !ok || rights[bookingFreeBusyRight] != true {
		return false
	}
	for name, right := range rights {
		if name != bookingFreeBusyRight && right != false {
			return false
		}
	}
	return true
}
