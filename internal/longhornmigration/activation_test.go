package longhornmigration

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
)

func activationBindingFixture(selection, name string, ordinal int) ActivationBinding {
	return ActivationBinding{Selection: selection, Name: name, NodeUID: fmt.Sprintf("node-%d", ordinal),
		ProviderID: fmt.Sprintf("hcloud://%d", 100+ordinal), MachineUUID: fmt.Sprintf("hardware-%d", ordinal),
		BootID: fmt.Sprintf("12345678-1234-4234-8234-%012x", ordinal), OSImage: "Talos fixture",
		LonghornUID: fmt.Sprintf("longhorn-%d", ordinal), EphemeralUUID: fmt.Sprintf("ephemeral-%d", ordinal),
		RawPartitionUUID: fmt.Sprintf("12345678-1234-4234-8234-%012x", 100+ordinal), PreparationUID: fmt.Sprintf("preparation-%d", ordinal)}
}

func activationRecordFixture() ActivationRecord {
	return ActivationRecord{Version: 1, Source: "1111111111111111111111111111111111111111", OwnerRun: "100", Completed: true,
		Targets: map[string]ActivationBinding{
			"temporary-v1-1": activationBindingFixture("temporary-v1-1", "autoscale-longhorn-v1-48cc0248100315b5", 1),
			"temporary-v1-2": activationBindingFixture("temporary-v1-2", "autoscale-longhorn-v1-593d9e9b9f04c557", 2),
			"temporary-v2-1": activationBindingFixture("temporary-v2-1", "autoscale-longhorn-v2-13a45a5e556b2239", 3),
		}}
}

// replacedRecordFixture replaces the first V1 member with an unpadded name,
// keeping the lost binding and the plan that had registered it.
func replacedRecordFixture() ActivationRecord {
	r := activationRecordFixture()
	lost := r.Targets["temporary-v1-1"]
	replacement := activationBindingFixture("temporary-v1-1", "autoscale-longhorn-v1-fe83f9b4f6e73d6", 4)
	replacement.Preparation = "longhorn-v2-prepare-temporary-v1-1-fe83f9b4f6e73d6"
	r.Targets = maps.Clone(r.Targets)
	r.Targets["temporary-v1-1"] = replacement
	r.Replaced = []ActivationReplacement{{Lost: lost, Replacement: replacement.Name, Source: r.Source, OwnerRun: r.OwnerRun}}
	r.Version, r.Source, r.OwnerRun = 2, "2222222222222222222222222222222222222222", "200"
	return r
}

func TestVerifyNodeAcceptsTheAutoscalersUnpaddedSuffix(t *testing.T) {
	pool := Pool{Name: "autoscale-longhorn-v1", Role: "v1", ServerType: "cpx42", Count: 2}
	node := func(name string) Object {
		return Object{"metadata": Object{"name": name, "uid": "uid", "resourceVersion": "1",
			"labels": Object{PoolLabel: "v1", "ksail.io/autoscaled": "true", "node.kubernetes.io/instance-type": "cpx42"}},
			"spec":   Object{"providerID": "hcloud://123"},
			"status": Object{"nodeInfo": Object{"systemUUID": "hardware"}, "conditions": []any{Object{"type": "Ready", "status": "True"}}}}
	}
	for _, name := range []string{"autoscale-longhorn-v1-fe83f9b4f6e73d6", "autoscale-longhorn-v1-48cc0248100315b5", "autoscale-longhorn-v1-1"} {
		if err := VerifyNode(node(name), pool); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"autoscale-longhorn-v1-10123456789abcdef", "autoscale-longhorn-v1-", "autoscale-longhorn-v1-FE83", "autoscale-longhorn-v1-fe83g", "autoscale-longhorn-v2-fe83"} {
		if VerifyNode(node(name), pool) == nil {
			t.Fatalf("%s was accepted as a V1 pool member", name)
		}
	}
}

func TestPreparationJournalNamesAReplacementReceiptBesideTheOriginal(t *testing.T) {
	if got := PreparationJournal("temporary-v1-1", "autoscale-longhorn-v1-fe83f9b4f6e73d6", true); got != "longhorn-v2-prepare-temporary-v1-1-fe83f9b4f6e73d6" {
		t.Fatal(got)
	}
	if got := PreparationJournal("temporary-v1-1", "autoscale-longhorn-v1-fe83f9b4f6e73d6", false); got != "longhorn-v2-prepare-temporary-v1-1" {
		t.Fatal(got)
	}
	b := replacedRecordFixture().Targets["temporary-v1-1"]
	if b.PreparationJournal() != b.Preparation || activationRecordFixture().Targets["temporary-v1-1"].PreparationJournal() != "longhorn-v2-prepare-temporary-v1-1" {
		t.Fatal("a binding did not name its own preparation receipt")
	}
}

func TestActivationRecordKeepsTheReplacedMemberAsHistory(t *testing.T) {
	for name, record := range map[string]ActivationRecord{"original": activationRecordFixture(), "replaced": replacedRecordFixture()} {
		if err := record.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeActivationRecord(data)
		if err != nil {
			t.Fatalf("%s did not decode: %v", name, err)
		}
		if decoded.Version != record.Version || len(decoded.Replaced) != len(record.Replaced) || !maps.Equal(decoded.Targets, record.Targets) {
			t.Fatalf("%s changed in decoding", name)
		}
	}
	// A second replacement of the same selection chains from the first.
	r := replacedRecordFixture()
	first := r.Targets["temporary-v1-1"]
	second := activationBindingFixture("temporary-v1-1", "autoscale-longhorn-v1-abc", 5)
	second.Preparation = "longhorn-v2-prepare-temporary-v1-1-abc"
	r.Targets["temporary-v1-1"] = second
	r.Replaced = append(r.Replaced, ActivationReplacement{Lost: first, Replacement: second.Name, Source: r.Source, OwnerRun: r.OwnerRun})
	if err := r.Validate(); err != nil {
		t.Fatal("a chained replacement was refused:", err)
	}
}

func TestActivationRecordRefusesAnUnchainedOrAmbiguousReplacement(t *testing.T) {
	cases := map[string]func(*ActivationRecord){
		"version 1 with history":          func(r *ActivationRecord) { r.Version = 1 },
		"version 2 without history":       func(r *ActivationRecord) { r.Replaced = nil },
		"unknown version":                 func(r *ActivationRecord) { r.Version = 3 },
		"retained V2 slot replaced":       func(r *ActivationRecord) { r.Replaced[0].Lost.Selection = "temporary-v2-1" },
		"replacement names the lost node": func(r *ActivationRecord) { r.Replaced[0].Replacement = r.Replaced[0].Lost.Name },
		"replacement in the V2 pool":      func(r *ActivationRecord) { r.Replaced[0].Replacement = "autoscale-longhorn-v2-fe83f9b4f6e73d6" },
		"history names another member": func(r *ActivationRecord) {
			r.Replaced[0].Replacement = "autoscale-longhorn-v1-abc"
		},
		"replacement without its own receipt": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-1"]
			b.Preparation = ""
			r.Targets["temporary-v1-1"] = b
		},
		"replacement under another receipt": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-1"]
			b.Preparation = "longhorn-v2-prepare-temporary-v1-1"
			r.Targets["temporary-v1-1"] = b
		},
		"untouched member claims a receipt": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-2"]
			b.Preparation = "longhorn-v2-prepare-temporary-v1-2-593d9e9b9f04c557"
			r.Targets["temporary-v1-2"] = b
		},
		"first lost member claims a replacement receipt": func(r *ActivationRecord) {
			r.Replaced[0].Lost.Preparation = "longhorn-v2-prepare-temporary-v1-1-48cc0248100315b5"
		},
		"replacement reuses the lost raw partition": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-1"]
			b.RawPartitionUUID = r.Replaced[0].Lost.RawPartitionUUID
			r.Targets["temporary-v1-1"] = b
		},
		"replacement reuses the lost preparation": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-1"]
			b.PreparationUID = r.Replaced[0].Lost.PreparationUID
			r.Targets["temporary-v1-1"] = b
		},
		"replacement reuses the lost hardware": func(r *ActivationRecord) {
			b := r.Targets["temporary-v1-1"]
			b.MachineUUID = r.Replaced[0].Lost.MachineUUID
			r.Targets["temporary-v1-1"] = b
		},
		"history lost its owner plan": func(r *ActivationRecord) { r.Replaced[0].OwnerRun = "" },
		"history over its bound": func(r *ActivationRecord) {
			r.Replaced = slices.Repeat(r.Replaced, maxReplacements+1)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := replacedRecordFixture()
			r.Replaced = slices.Clone(r.Replaced)
			mutate(&r)
			if r.Validate() == nil {
				t.Fatal("an unproven replacement history was accepted")
			}
		})
	}
}

func TestActivationRecordRefusesUnknownReplacementFields(t *testing.T) {
	data, err := json.Marshal(replacedRecordFixture())
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err = json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["replaced"].([]any)[0].(map[string]any)["note"] = "foreign"
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeActivationRecord(data); err == nil {
		t.Fatal("an unknown history field was accepted")
	}
}

func TestRecordedAssignmentOnlyFollowsAReplacedRoster(t *testing.T) {
	if RecordedAssignment(activationRecordFixture().Targets) != nil {
		t.Fatal("an original roster stopped resolving by sorted name")
	}
	assignment := RecordedAssignment(replacedRecordFixture().Targets)
	if len(assignment) != 3 || assignment["temporary-v1-1"] != "autoscale-longhorn-v1-fe83f9b4f6e73d6" || assignment["temporary-v1-2"] != "autoscale-longhorn-v1-593d9e9b9f04c557" {
		t.Fatalf("a replaced roster was not followed: %v", assignment)
	}
}
