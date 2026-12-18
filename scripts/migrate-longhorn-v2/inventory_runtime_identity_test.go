package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type ephemeralIdentityReader struct {
	uuid string
	err  error
}

func (ephemeralIdentityReader) ListReplicas(context.Context) (longhorninventory.Listing, error) {
	return longhorninventory.Listing{}, errors.New("unused")
}

func (ephemeralIdentityReader) BootID(context.Context) (string, error) {
	return "", errors.New("unused")
}

func (r ephemeralIdentityReader) RebuiltEphemeralUUID(context.Context, string) (string, error) {
	return r.uuid, r.err
}

type plainInventoryReader struct{ ephemeralIdentityReader }

func (plainInventoryReader) RebuiltEphemeralUUID() {}

// A held EPHEMERAL identity read must name the fixed check that held, so a
// production hold can be diagnosed, and must never print device identities.
func TestRecoveredEphemeralUUIDNamesTheCheckThatHeld(t *testing.T) {
	const partition = "12345678-1234-4234-8234-000000000045"
	const container = "12345678-1234-4234-8234-000000000046"
	native := func(uuid string, err error) inventoryReaderFactory {
		return func(context.Context, string) (nativeReplicaReader, func() error, error) {
			return ephemeralIdentityReader{uuid: uuid, err: err}, func() error { return nil }, nil
		}
	}
	cases := []struct {
		name, gpt, want string
		open            inventoryReaderFactory
	}{
		{"resolved", partition, "", native(container, nil)},
		{"no GPT identity", "", "the status has no GPT partition identity", native(container, nil)},
		{"reader unavailable", partition, "no node-bound native reader", func(context.Context, string) (nativeReplicaReader, func() error, error) {
			return nil, nil, errors.New("dial " + container)
		}},
		{"reader closes badly", partition, "the native reader did not close cleanly", func(context.Context, string) (nativeReplicaReader, func() error, error) {
			return ephemeralIdentityReader{uuid: container}, func() error { return errors.New("close") }, nil
		}},
		{"reader lacks the read", partition, "the native reader cannot read it", func(context.Context, string) (nativeReplicaReader, func() error, error) {
			return plainInventoryReader{}, func() error { return nil }, nil
		}},
		{"untyped native error", partition, "native diagnostic=unknown", native("", errors.New("private "+container))},
		{"non-UUID identity", partition, "the native identity is not a UUID", native("not-a-uuid", nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uuid, err := recoveredEphemeralUUID(context.Background(), "10.0.0.8", object{"spec": object{"partitionUUID": tc.gpt}}, tc.open)
			if tc.want == "" {
				if err != nil || uuid != container {
					t.Fatalf("identity did not resolve: %q %v", uuid, err)
				}
				return
			}
			if err == nil || uuid != "" || !errors.Is(err, errInventory) {
				t.Fatalf("uncertain identity was not held as an inventory refusal: %q %v", uuid, err)
			}
			if !strings.HasSuffix(err.Error(), "EPHEMERAL container identity held: "+tc.want) {
				t.Fatalf("hold %q does not name %q", err, tc.want)
			}
			if strings.Contains(err.Error(), container) || strings.Contains(err.Error(), partition) || strings.Contains(err.Error(), "10.0.0.8") {
				t.Fatal("hold exposed a device or node identity")
			}
		})
	}
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if uuid, err := recoveredEphemeralUUID(expired, "10.0.0.8", object{"spec": object{"partitionUUID": partition}}, native(container, nil)); err == nil || uuid != "" ||
		!strings.HasSuffix(err.Error(), "EPHEMERAL container identity held: the command deadline passed") {
		t.Fatalf("an expired deadline was not named apart from a close failure: %q %v", uuid, err)
	}
	if uuid, err := recoveredEphemeralUUID(context.Background(), "10.0.0.8", object{"spec": object{"uuid": container}}, nil); err != nil || uuid != container {
		t.Fatal("a located EPHEMERAL must use its recorded identity without a native read")
	}
}

// The unused-storage hold names the storage root's unexpected children, at
// most eight of them, with its counts.
func TestUnusedParentHeldNamesWhatTheStorageRootHolds(t *testing.T) {
	report := longhorninventory.StorageRootReport{Directories: 3, Files: 1, OtherEntries: 1, Unexpected: []string{".lock"}}
	if got := unusedParentHeld(report); got != "the storage root holds more than its unused cache directories [directories=3 files=1 other=1 replicas=false backing-images=false unexpected=.lock]" {
		t.Fatalf("hold was %q", got)
	}
	report.Unexpected = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	if got := unusedParentHeld(report); !strings.HasSuffix(got, "unexpected=a,b,c,d,e,f,g,h,+2 more]") {
		t.Fatalf("hold did not bound its names: %q", got)
	}
	if len(report.Unexpected) != 10 || report.Unexpected[8] != "i" {
		t.Fatal("bounding the names changed the report")
	}
}
