package main

import (
	"context"
	"time"
)

const (
	bookingMarkerUID      = "portal-availability-proof@devantler.tech"
	bookingMarkerDuration = 15 * time.Minute
)

// reconcileBookingMarker creates a single historical event on the approved
// calendar. The runtime can use its busy interval to distinguish working
// delegated reads from an empty response after access has been lost.
func (m management) reconcileBookingMarker(ctx context.Context, owner, calendar string, start, now time.Time) error {
	if !jmapIDPattern.MatchString(owner) || !jmapIDPattern.MatchString(calendar) ||
		start.IsZero() || start.Nanosecond() != 0 || !start.Add(bookingMarkerDuration).Before(now) {
		return errConfiguration
	}
	marker := map[string]any{
		"uid": bookingMarkerUID, "calendarIds": map[string]any{calendar: true},
		"start": start.UTC().Format("2006-01-02T15:04:05"), "timeZone": "Etc/UTC",
		"duration": "PT15M", "freeBusyStatus": "busy",
	}
	// Take the event state before searching by UID, so an intervening write
	// cannot race between the absence check and conditional creation.
	state, _, err := m.bookingMarkerEvents(ctx, owner, []string{})
	if err != nil {
		return err
	}
	id, err := m.bookingMarkerID(ctx, owner)
	if err != nil {
		return err
	}
	if id != "" {
		return m.verifyBookingMarker(ctx, owner, calendar, id, marker)
	}
	marker["@type"], marker["title"] = "Event", "Portal availability check"
	created, err := m.callJMAP(ctx, "CalendarEvent/set", calendarCapability, map[string]any{
		"accountId": owner, "ifInState": state, "create": map[string]any{"proof": marker},
	})
	if err != nil || created["accountId"] != owner || created["notCreated"] != nil {
		return errConfiguration
	}
	events, _ := created["created"].(map[string]any)
	createdMarker, _ := events["proof"].(map[string]any)
	createdID, _ := createdMarker["id"].(string)
	if len(events) != 1 || !jmapIDPattern.MatchString(createdID) {
		return errConfiguration
	}
	id, err = m.bookingMarkerID(ctx, owner)
	if err != nil || id != createdID {
		return errConfiguration
	}
	return m.verifyBookingMarker(ctx, owner, calendar, id, marker)
}

func (m management) bookingMarkerID(ctx context.Context, owner string) (string, error) {
	result, err := m.callJMAP(ctx, "CalendarEvent/query", calendarCapability, map[string]any{
		"accountId": owner, "filter": map[string]string{"uid": bookingMarkerUID}, "limit": 2,
	})
	if err != nil {
		return "", err
	}
	ids, ok := result["ids"].([]any)
	if result["accountId"] != owner || !ok || len(ids) > 1 {
		return "", errConfiguration
	}
	if len(ids) == 0 {
		return "", nil
	}
	id, ok := ids[0].(string)
	if !ok || !jmapIDPattern.MatchString(id) {
		return "", errConfiguration
	}
	return id, nil
}

func (m management) bookingMarkerEvents(ctx context.Context, owner string, ids []string) (string, []any, error) {
	result, err := m.callJMAP(ctx, "CalendarEvent/get", calendarCapability, map[string]any{
		"accountId": owner, "ids": ids, "properties": []string{
			"id", "uid", "calendarIds", "start", "timeZone", "duration", "freeBusyStatus", "status",
			"recurrenceRules", "excludedRecurrenceRules", "recurrenceOverrides", "participants",
		},
	})
	if err != nil {
		return "", nil, err
	}
	state, hasState := result["state"].(string)
	list, hasList := result["list"].([]any)
	notFound, hasNotFound := result["notFound"].([]any)
	if result["accountId"] != owner || !hasState || state == "" || len(state) > 128 ||
		!hasList || len(list) != len(ids) || !hasNotFound || len(notFound) != 0 {
		return "", nil, errConfiguration
	}
	return state, list, nil
}

func (m management) verifyBookingMarker(ctx context.Context, owner, calendar, id string, marker map[string]any) error {
	_, events, err := m.bookingMarkerEvents(ctx, owner, []string{id})
	if err != nil {
		return err
	}
	event, ok := events[0].(map[string]any)
	if !ok || event["id"] != id || event["recurrenceRules"] != nil || event["excludedRecurrenceRules"] != nil ||
		event["recurrenceOverrides"] != nil || event["participants"] != nil {
		return errConfiguration
	}
	if status := event["status"]; status != nil && status != "confirmed" {
		return errConfiguration
	}
	for _, field := range []string{"uid", "start", "timeZone", "duration", "freeBusyStatus"} {
		if event[field] != marker[field] {
			return errConfiguration
		}
	}
	calendars, _ := event["calendarIds"].(map[string]any)
	if len(calendars) != 1 || calendars[calendar] != true {
		return errConfiguration
	}
	return nil
}
