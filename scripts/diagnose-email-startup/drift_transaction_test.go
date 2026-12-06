package main

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestScheduledMailDriftRestoresItsChange(t *testing.T) {
	const marker = "Webmail scheduled drift drill 123"
	for _, scenario := range []struct {
		name        string
		description string
		lostReply   bool
		cancel      bool
		concurrent  string
		wantErr     bool
		wantWrites  []string
		wantFinal   string
	}{
		{name: "verified", description: "Webmail", wantWrites: []string{marker, "Webmail"}, wantFinal: "Webmail"},
		{name: "write response lost", description: "Webmail", lostReply: true, wantErr: true, wantWrites: []string{marker, "Webmail"}, wantFinal: "Webmail"},
		{name: "cancelled observation", description: "Webmail", cancel: true, wantErr: true, wantWrites: []string{marker, "Webmail"}, wantFinal: "Webmail"},
		{name: "another operator changed the field", description: "Webmail", concurrent: "Operator note", wantErr: true, wantWrites: []string{marker}, wantFinal: "Operator note"},
		{name: "already drifted", description: "Operator note", wantErr: true, wantFinal: "Operator note"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			current := driftClient{id: "client1", description: scenario.description, fingerprint: "kept"}
			var writes []string
			control := driftControl{
				load: func(ctx context.Context) (driftClient, error) {
					return current, ctx.Err()
				},
				setDescription: func(ctx context.Context, id, description string) error {
					if ctx.Err() != nil || id != current.id {
						t.Fatalf("write used a cancelled context or a different object")
					}
					writes = append(writes, description)
					current.description = description
					if scenario.lostReply && description == marker {
						return errors.New("simulated lost response")
					}
					return nil
				},
				observe: func(ctx context.Context) error {
					if current.description != marker {
						t.Fatal("looked for drift before verifying its change")
					}
					if scenario.concurrent != "" {
						current.description = scenario.concurrent
					}
					if scenario.cancel {
						cancel()
					}
					return ctx.Err()
				},
			}
			err := exerciseMailDrift(ctx, marker, control)
			if (err != nil) != scenario.wantErr || !slices.Equal(writes, scenario.wantWrites) || current.description != scenario.wantFinal {
				t.Fatalf("error=%v writes=%v final=%q", err, writes, current.description)
			}
		})
	}
}
