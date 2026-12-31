package clientwork_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	work "github.com/devantler-tech/platform/scripts/client-work"
)

func TestOneTurn(t *testing.T) {
	const (
		id      = "00000000-0000-4000-8000-000000000001"
		request = "00000000-0000-4000-8000-000000000002"
	)
	for _, scenario := range []string{"complete", "expiry", "unknown create", "old revision", "suspended", "partial upload", "abort", "unpriced", "delete pending", "revoke failed"} {
		t.Run(scenario, func(t *testing.T) {
			l, a, g := grant()
			f := setup(t)
			f.lease = l
			g.Transport = roundTrip(f.reply)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls []string
			step := func(name string) { calls = append(calls, name) }
			refused := errors.New("refused")
			s := work.Sandbox{RequestID: request, Revision: "golden"}
			s.CLI = func(c context.Context, args ...string) ([]byte, error) {
				if c.Err() != nil {
					t.Fatal("canceled cleanup")
				}
				if slices.Equal(args, []string{"--namespace", "client-work", "sandbox", "delete", id, "-o", "json"}) {
					step("delete")
					state := "DELETED"
					if scenario == "delete pending" {
						state = "DELETING"
					}
					return fmt.Appendf(nil, `{"id":%q,"state":"RUNTIME_STATE_%s","operation":"RUNTIME_OPERATION_NONE"}`, id, state), nil
				}
				if !slices.Equal(args, []string{"--namespace", "client-work", "sandbox", "create", "client-turn", "--request-id", request + "-4", "--ttl", "15m", "-o", "json"}) {
					t.Fatal("unexpected CLI operation", args)
				}
				step("create")
				if scenario == "unknown create" {
					return nil, refused
				}
				expires := time.Now().Add(15 * time.Minute)
				revision, state := "golden", "READY"
				switch scenario {
				case "expiry":
					expires = l.TurnEnds
				case "old revision":
					revision = "stale"
				case "suspended":
					state = "SUSPENDED"
				}
				return fmt.Appendf(nil, `{"id":%q,"sandboxTemplate":{"name":"client-turn","namespace":"client-work"},
      "expiresAt":%q,"preparedRevision":%q,"operation":"RUNTIME_OPERATION_NONE","state":"RUNTIME_STATE_%s"}`,
					id, expires.UTC().Format(time.RFC3339), revision, state), nil
			}
			s.WriteFile = func(c context.Context, target, path string, b []byte) error {
				step("upload")
				if target != id || path != "site.txt" || string(b) != "one" {
					t.Fatal("foreign checkout")
				}
				if scenario == "partial upload" {
					return refused
				}
				return c.Err()
			}
			s.Revoke = func(c context.Context) error {
				step("revoke")
				if scenario == "revoke failed" {
					return refused
				}
				return c.Err()
			}
			task := func(c context.Context, target string, turn *work.Turn) (int64, int64, error) {
				step("work")
				if target != id {
					t.Fatal("wrong guest")
				}
				if scenario == "abort" {
					cancel()
					return -1, -1, refused
				}
				if scenario == "unpriced" {
					return -1, 0, nil
				}
				_, err := turn.Publish(c, work.Change{Action: "branch"}, f.renew)
				return 102, 12, err
			}
			row, latest, err := work.Run(ctx, l, a, g, s, task)
			if (err == nil) != (scenario == "complete") {
				t.Fatal("incorrect result", err)
			}
			want := "create upload work revoke delete"
			switch scenario {
			case "expiry", "old revision", "suspended":
				want = "create revoke delete"
			case "unknown create":
				want = "create revoke"
			case "partial upload":
				want = "create upload revoke delete"
			case "complete":
				if latest.Fence != 5 || !row.Revoked || !row.Deleted || row.InitialFence != 4 ||
					*row.ModelMicroUSD != 102 || *row.ComputeMicroEUR != 12 {
					t.Fatal("receipt or release position")
				}
			case "unpriced":
				if row.ModelMicroUSD != nil {
					t.Fatal("reported free")
				}
			}
			if strings.Join(calls, " ") != want {
				t.Fatal("unexpected lifecycle", calls)
			}
			data, err := json.Marshal(row)
			if err != nil || strings.Contains(string(data), l.Item) || strings.Contains(string(data), repository) {
				t.Fatal("invalid receipt")
			}
		})
	}
}
