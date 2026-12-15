package main

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestScheduledMailDriftRemovesOnlyItsRegistration(t *testing.T) {
	for _, scenario := range []struct {
		name               string
		preexisting        bool
		createResponseLost bool
		removeResponseLost bool
		cancelObservation  bool
		editBeforeRemove   bool
		createdIDChanged   bool
		wantErr            bool
		wantWrites         []string
		wantRegistration   string
	}{
		{name: "verified", wantWrites: []string{"create", "remove:disposable"}},
		{name: "lost creation response", createResponseLost: true, wantErr: true, wantWrites: []string{"create", "remove:disposable"}},
		{name: "lost removal response", removeResponseLost: true, wantWrites: []string{"create", "remove:disposable"}},
		{name: "cancelled observation", cancelObservation: true, wantErr: true, wantWrites: []string{"create", "remove:disposable"}},
		{name: "operator writes between cleanup read and write", editBeforeRemove: true, wantWrites: []string{"create", "remove:disposable"}},
		{name: "registration replaced while observing", createdIDChanged: true, wantErr: true, wantWrites: []string{"create"}, wantRegistration: "replacement"},
		{name: "preexisting registration", preexisting: true, wantErr: true, wantRegistration: "preexisting"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var registration string
			if scenario.preexisting {
				registration = "preexisting"
			}
			webmailDescription := "Webmail"
			var writes []string
			control := driftControl{
				load: func(ctx context.Context) (string, error) {
					return registration, ctx.Err()
				},
				create: func(ctx context.Context) (string, error) {
					if ctx.Err() != nil || registration != "" {
						t.Fatal("creation used a cancelled context or replaced an object")
					}
					writes = append(writes, "create")
					registration = "disposable"
					if scenario.createResponseLost {
						return "", errors.New("simulated lost create response")
					}
					return registration, nil
				},
				remove: func(ctx context.Context, id string) error {
					if scenario.editBeforeRemove {
						webmailDescription = "Operator note"
					}
					if ctx.Err() != nil || id != "disposable" || id != registration {
						t.Fatal("removal used a cancelled context or targeted another object")
					}
					writes = append(writes, "remove:"+id)
					registration = ""
					if scenario.removeResponseLost {
						return errors.New("simulated lost removal response")
					}
					return nil
				},
				observe: func(ctx context.Context) error {
					if registration != "disposable" {
						t.Fatal("looked for drift before verifying the new registration")
					}
					if scenario.createdIDChanged {
						registration = "replacement"
					}
					if scenario.cancelObservation {
						cancel()
					}
					return ctx.Err()
				},
			}
			err := exerciseMailDrift(ctx, control)
			if (err != nil) != scenario.wantErr || !slices.Equal(writes, scenario.wantWrites) || registration != scenario.wantRegistration {
				t.Fatalf("error=%v writes=%v remaining registration=%q", err, writes, registration)
			}
			if scenario.editBeforeRemove && webmailDescription != "Operator note" {
				t.Fatal("cleanup failed to preserve the operator's edit")
			}
		})
	}
}
