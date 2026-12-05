package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestFleetDMRecoveredDestinationProbeAcceptsOnlyTheOwnedReadOnlyTarget(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	record := fleetDMCutoverRecord{Run: "7100002", Source: strings.Repeat("c", 40),
		Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage}}
	desired := fleetDMDestinationRecheckPod(record)
	if value(desired, "spec", "securityContext", "fsGroup") != nil ||
		value(desired, "spec", "automountServiceAccountToken") != false {
		t.Fatal("a read-only proof cannot change filesystem ownership or use a service account token")
	}
	for _, drift := range []string{"", "terminating", "foreign owner", "original claim", "writable volume", "writable mount"} {
		t.Run(drift, func(t *testing.T) {
			observed := fleetDMDestinationRecheckPod(record)
			metadata := valueObject(observed, "metadata")
			metadata["uid"], metadata["resourceVersion"] = "94ebec25-77de-4a46-8b10-a06a258ff6af", "121"
			volume := value(observed, "spec", "volumes").([]any)[0].(object)
			claim := valueObject(volume, "persistentVolumeClaim")
			container := value(observed, "spec", "containers").([]any)[0].(object)
			mount := value(container, "volumeMounts").([]any)[0].(object)
			if claim["claimName"] != stage.Claim.Name || claim["readOnly"] != true || mount["readOnly"] != true {
				t.Fatal("the generated probe must mount the exact retained destination read-only")
			}
			switch drift {
			case "terminating":
				metadata["deletionTimestamp"] = "2026-01-02T03:04:05Z"
			case "foreign owner":
				valueObject(metadata, "annotations")[fleetDMRecheckOwner] = stage.Run + ":" + stage.Source
			case "original claim":
				claim["claimName"] = original.Volume.Claim
			case "writable volume":
				delete(claim, "readOnly")
			case "writable mount":
				delete(mount, "readOnly")
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 ||
					args[2] != "get" || args[3] != "pod" || args[4] != text(desired, "metadata", "name") {
					t.Fatalf("unexpected probe read: %s %v", program, args)
				}
				return json.Marshal(observed)
			}}
			found, err := c.readFleetDMDestinationRecheckPod(t.Context(), desired, stage.Node)
			accepted := drift == "" || drift == "terminating"
			if (err == nil) != accepted || (found != nil) != accepted {
				t.Fatalf("unexpected probe readback: %v", err)
			}
		})
	}
}
