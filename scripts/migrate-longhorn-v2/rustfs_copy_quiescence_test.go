package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRustFSCopyRequiresOriginalDetachedWithoutAnAlias(t *testing.T) {
	for _, scenario := range []string{"detached", "writer present", "backend replaced", "native ticket remains", "inline attachment remains", "idle alias"} {
		t.Run(scenario, func(t *testing.T) {
			r := rustFSDetachedCopyFixture()
			o := rustFSServingFixture()
			r.Original = benchmarkIdentity(o.claim)
			r.OriginalPV = benchmarkIdentity(o.pv)
			r.OriginalVolume = benchmarkIdentity(o.volume)
			o.volume["status"] = object{"state": "detached"}
			name := r.OriginalVolume.Name
			ticket := rustFSObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", name, 25,
				object{"volume": name}, object{})
			valueObject(ticket, "metadata")["ownerReferences"] = []any{
				object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": name, "uid": r.OriginalVolume.UID},
			}
			pods, csi := []object{}, []object{}
			pvs := []object{o.pv}
			switch scenario {
			case "writer present":
				pods = o.pods
			case "backend replaced":
				valueObject(o.volume, "metadata")["uid"] = rustFSFixtureUID(26)
				value(ticket, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = text(o.volume, "metadata", "uid")
			case "native ticket remains":
				valueObject(ticket, "spec")["attachmentTickets"] = object{"old-writer": object{}}
			case "inline attachment remains":
				csi = append(csi, object{"spec": object{"source": object{"inlineVolumeSpec": object{"csi": object{"volumeHandle": name}}}}})
			case "idle alias":
				alias := rustFSObject("v1", "PersistentVolume", "", "unexpected-alias", 27,
					object{"csi": object{"driver": "driver.longhorn.io", "volumeHandle": name}}, object{"phase": "Available"})
				pvs = append(pvs, alias)
			}
			readback := map[string]any{
				"pods --output=json --namespace=ate-system":                                            object{"items": pods},
				"persistentvolumeclaim rustfs-data --output=json --namespace=ate-system":               o.claim,
				"persistentvolumes --output=json":                                                      object{"items": pvs},
				"volumes.longhorn.io " + name + " --output=json --namespace=longhorn-system":           o.volume,
				"volumeattachments.longhorn.io " + name + " --output=json --namespace=longhorn-system": ticket,
				"volumeattachments.storage.k8s.io --output=json":                                       object{"items": csi},
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatalf("unexpected source readback command: %s %v", program, args)
				}
				response, ok := readback[strings.Join(args[3:], " ")]
				if !ok {
					t.Fatalf("unexpected source readback request: %v", args)
				}
				return json.Marshal(response)
			}}
			err := c.verifyRustFSOriginalDetached(t.Context(), r)
			if (err == nil) != (scenario == "detached") {
				t.Fatalf("unexpected original detached verification: %v", err)
			}
		})
	}
}
