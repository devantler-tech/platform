package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestClickHouseExistingStageBackupExclusionBindsTheOriginalClaim(t *testing.T) {
	const run = "12345678901"
	source := strings.Repeat("a", 40)
	for _, trial := range []struct {
		name               string
		labelMap, replaced bool
	}{
		{name: "create missing label map"},
		{name: "preserve other labels", labelMap: true},
		{name: "reject replaced claim", replaced: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			desired := corootClickHouseStagingClaim(run, source)
			current := corootClickHouseStagingClaim(run, source)
			metadata := valueObject(current, "metadata")
			metadata["uid"], metadata["resourceVersion"] = "d74e8cfd-0a61-408f-9457-35424901cf66", "10"
			delete(metadata, "labels")
			if trial.labelMap {
				metadata["labels"] = object{"owner-label": "keep"}
			}
			valueObject(current, "spec")["volumeName"] = "pvc-" + text(metadata, "uid")
			id := benchmarkIdentity(current)
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "git" && inventoryReadAllowed(program, args...):
					return []byte(source + "\trefs/heads/main\n"), nil
				case program == "kubectl" && len(args) >= 5 && slices.Equal(args[:5], []string{"--context=admin@prod", "--request-timeout=20s", "patch", "persistentvolumeclaim", id.Name}):
					writes++
					var ops []object
					if json.Unmarshal(input, &ops) != nil || len(ops) != 3 || text(ops[0], "value") != id.UID || text(ops[1], "value") != "10" || text(ops[2], "op") != "add" {
						t.Fatal("the patch did not use the exact claim UID and revision")
					}
					if trial.labelMap {
						if text(ops[2], "path") != "/metadata/labels/velero.io~1exclude-from-backup" || text(ops[2], "value") != "true" {
							t.Fatal("the patch would replace unrelated labels")
						}
						valueObject(metadata, "labels")[corootClickHouseBackupExcludeLabel] = "true"
					} else {
						if text(ops[2], "path") != "/metadata/labels" || text(ops[2], "value", corootClickHouseBackupExcludeLabel) != "true" {
							t.Fatal("the patch did not initialize the absent label map")
						}
						metadata["labels"] = ops[2]["value"]
					}
					metadata["resourceVersion"] = "11"
					return nil, io.ErrUnexpectedEOF
				case program == "kubectl" && len(args) >= 5 && args[2] == "get" && args[3] == "persistentvolumeclaim" && args[4] == id.Name:
					if trial.replaced {
						metadata["uid"] = "857e4b54-cf48-4137-b0a2-2701a1bd79c3"
					}
					return json.Marshal(current)
				default:
					t.Fatal("backup exclusion attempted another command")
					return nil, nil
				}
			}}
			stage := corootClickHouseStage{c: c, source: source, record: corootClickHouseStageRecord{Claim: id}}
			updated, err := stage.excludeClaimFromBackup(t.Context(), current, desired)
			if trial.replaced {
				if err == nil || updated != nil || writes != 1 {
					t.Fatal("replacement claim counted as the original staging claim")
				}
				return
			}
			if err != nil || writes != 1 || !corootClickHouseStageBackupExcluded(updated) || trial.labelMap && text(updated, "metadata", "labels", "owner-label") != "keep" {
				t.Fatalf("complete readback did not settle the lost patch response, writes=%d error=%v", writes, err)
			}
			if _, err := stage.excludeClaimFromBackup(t.Context(), updated, desired); err != nil || writes != 1 {
				t.Fatalf("an already excluded claim was rewritten: %v", err)
			}
		})
	}
}
