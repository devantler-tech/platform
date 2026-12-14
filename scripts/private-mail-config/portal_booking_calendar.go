package main

import "context"

const calendarCapability = "urn:ietf:params:jmap:calendars"
const bookingFreeBusyRight = "mayReadFreeBusy"

// reconcileBookingAvailability patches only the booking principal's rights on
// the approved calendar. It leaves concurrent edits and unrelated shares alone.
func (m management) reconcileBookingAvailability(ctx context.Context, owner, booking, calendar string) error {
	if !jmapIDPattern.MatchString(owner) || !jmapIDPattern.MatchString(booking) || !jmapIDPattern.MatchString(calendar) || owner == booking {
		return errConfiguration
	}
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
