package longhornmigration

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	// ActivationJournal is the fixed three-worker raw registration receipt.
	ActivationJournal = "longhorn-v2-temporary-activation"
	// ActivationOwner binds registered storage to that receipt's Kubernetes UID.
	ActivationOwner = "storage.platform.devantler.tech/v2-activation"
	// maxReplacements bounds the replacement history a plan may carry.
	maxReplacements = 8
)

// ActivationBinding retains the native identities verified before registration.
type ActivationBinding struct {
	Selection        string `json:"selection"`
	Name             string `json:"name"`
	NodeUID          string `json:"nodeUID"`
	ProviderID       string `json:"providerID"`
	MachineUUID      string `json:"machineUUID"`
	BootID           string `json:"bootID"`
	OSImage          string `json:"osImage"`
	LonghornUID      string `json:"longhornUID"`
	EphemeralUUID    string `json:"ephemeralUUID"`
	RawPartitionUUID string `json:"rawPartitionUUID"`
	PreparationUID   string `json:"preparationUID,omitempty"`
	// Preparation names the preparation receipt of a member that replaced a
	// lost one. An original member uses its selection's fixed receipt.
	Preparation string `json:"preparation,omitempty"`
}

// SameStorageIdentity compares the durable worker, partition and preparation
// identities. Boot and OS observations describe the original read bracket; a
// later caller must freshly prove its own bracket rather than reuse those values.
func (b ActivationBinding) SameStorageIdentity(other ActivationBinding) bool {
	b.BootID, b.OSImage = "", ""
	other.BootID, other.OSImage = "", ""
	return b == other
}

// PreparationJournal names the receipt that prepared this member's raw disk.
func (b ActivationBinding) PreparationJournal() string {
	if b.Preparation != "" {
		return b.Preparation
	}
	return PreparationJournal(b.Selection, b.Name, false)
}

// PreparationJournal names a member's preparation receipt. A replacement gets
// its own receipt beside the one it supersedes, so the replaced member's
// record is kept unchanged as history.
func PreparationJournal(selection, name string, replacement bool) string {
	journal := "longhorn-v2-prepare-" + selection
	if replacement {
		journal += "-" + name[strings.LastIndex(name, "-")+1:]
	}
	return journal
}

// ActivationReplacement keeps a lost member's binding, the member that took
// over its selection, and the plan identity that had registered the lost one.
type ActivationReplacement struct {
	Lost        ActivationBinding `json:"lost"`
	Replacement string            `json:"replacement"`
	Source      string            `json:"source"`
	OwnerRun    string            `json:"ownerRun"`
}

// ActivationRecord binds registration and canary acceptance to the same plan.
// Version 1 is the original registration. Version 2 adds the history of
// replaced members, oldest first; Targets always names the current members.
type ActivationRecord struct {
	Version   int                          `json:"version"`
	Source    string                       `json:"source"`
	OwnerRun  string                       `json:"ownerRun"`
	Targets   map[string]ActivationBinding `json:"targets"`
	Completed bool                         `json:"completed"`
	Replaced  []ActivationReplacement      `json:"replaced,omitempty"`
}

var errActivation = errors.New("temporary raw storage identity or registration ownership is unproven")

var (
	activationSource = regexp.MustCompile(`^[0-9a-f]{40}$`)
	activationRun    = regexp.MustCompile(`^[1-9][0-9]*$`)
	activationUUID   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	activationNode   = regexp.MustCompile(`^autoscale-longhorn-(v[12])-` + NodeSuffix + `$`)
)

// ActivationSelections returns the fixed roster without exposing mutable state.
func ActivationSelections() [3]string {
	return [3]string{"temporary-v1-1", "temporary-v1-2", "temporary-v2-1"}
}

// RecordedAssignment returns the recorded member of every selection once any
// member has been replaced. Otherwise it returns nil: original members were
// assigned by sorted name inside each pool, and callers keep that resolution.
func RecordedAssignment(targets map[string]ActivationBinding) map[string]string {
	replaced := false
	assignment := make(map[string]string, len(targets))
	for selection, binding := range targets {
		assignment[selection] = binding.Name
		replaced = replaced || binding.Preparation != ""
	}
	if !replaced {
		return nil
	}
	return assignment
}

// DecodeActivationRecord rejects oversized, duplicate, aliased and unknown JSON.
func DecodeActivationRecord(data []byte) (ActivationRecord, error) {
	if len(data) == 0 || len(data) > 32<<10 {
		return ActivationRecord{}, errActivation
	}
	fields := []string{"selection", "name", "nodeUID", "providerID", "machineUUID", "bootID", "osImage", "longhornUID", "ephemeralUUID", "rawPartitionUUID", "preparationUID", "preparation"}
	canonical := map[string][]string{
		"":                {"version", "source", "ownerRun", "targets", "completed", "replaced"},
		"replaced[]":      {"lost", "replacement", "source", "ownerRun"},
		"replaced[].lost": fields,
	}
	for _, selection := range ActivationSelections() {
		canonical["targets."+selection] = fields
	}
	if strictjson.Validate(data, canonical) != nil {
		return ActivationRecord{}, errActivation
	}
	var record ActivationRecord
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || record.Validate() != nil {
		return ActivationRecord{}, errActivation
	}
	return record, nil
}

// Validate requires the three distinct workers, partitions and preparation UIDs.
// Every replaced member stays distinct from every current one, and each
// selection's history must chain to its current member. It validates receipt
// structure; native callers still establish live acceptance.
func (r ActivationRecord) Validate() error {
	versioned := r.Version == 1 && len(r.Replaced) == 0 || r.Version == 2 && len(r.Replaced) > 0
	if !activationSource.MatchString(r.Source) || !activationRun.MatchString(r.OwnerRun) || len(r.Targets) != 3 || len(r.Replaced) > maxReplacements || !versioned {
		return errActivation
	}
	identities := newActivationIdentities()
	successor := map[string]string{}
	for _, history := range r.Replaced {
		selection := history.Lost.Selection
		if selection != "temporary-v1-1" && selection != "temporary-v1-2" || !activationSource.MatchString(history.Source) || !activationRun.MatchString(history.OwnerRun) ||
			!validActivationBinding(history.Lost, selection) || history.Replacement == history.Lost.Name ||
			!activationNode.MatchString(history.Replacement) || !strings.HasPrefix(history.Replacement, "autoscale-longhorn-v1-") {
			return errActivation
		}
		// A later replacement of the same selection replaced the member the
		// previous replacement installed, which used its own receipt.
		preparation := ""
		if previous, replaced := successor[selection]; replaced {
			if previous != history.Lost.Name {
				return errActivation
			}
			preparation = PreparationJournal(selection, history.Lost.Name, true)
		}
		if history.Lost.Preparation != preparation || !identities.add(history.Lost) {
			return errActivation
		}
		successor[selection] = history.Replacement
	}
	for _, selection := range ActivationSelections() {
		b, ok := r.Targets[selection]
		if !ok || !validActivationBinding(b, selection) {
			return errActivation
		}
		preparation := ""
		if current, replaced := successor[selection]; replaced {
			if current != b.Name {
				return errActivation
			}
			preparation = PreparationJournal(selection, b.Name, true)
		}
		if b.Preparation != preparation || !identities.add(b) {
			return errActivation
		}
	}
	return nil
}

func validActivationBinding(b ActivationBinding, selection string) bool {
	return b.Selection == selection && activationNode.MatchString(b.Name) &&
		strings.HasPrefix(b.Name, "autoscale-longhorn-"+strings.Split(selection, "-")[1]+"-") &&
		b.NodeUID != "" && regexp.MustCompile(`^hcloud://[1-9][0-9]*$`).MatchString(b.ProviderID) && b.MachineUUID != "" &&
		activationUUID.MatchString(b.BootID) && b.OSImage != "" && b.LonghornUID != "" && b.EphemeralUUID != "" &&
		activationUUID.MatchString(strings.ToLower(b.RawPartitionUUID)) && !strings.EqualFold(b.RawPartitionUUID, b.EphemeralUUID) &&
		b.PreparationUID != ""
}

// activationIdentities refuses any worker, partition or preparation identity
// shared by two bindings, current or replaced.
type activationIdentities [8]map[string]bool

func newActivationIdentities() activationIdentities {
	var seen activationIdentities
	for i := range seen {
		seen[i] = map[string]bool{}
	}
	return seen
}

func (seen activationIdentities) add(b ActivationBinding) bool {
	for i, identity := range []string{b.Name, b.NodeUID, b.ProviderID, strings.ToLower(b.MachineUUID), b.LonghornUID, strings.ToLower(b.EphemeralUUID), strings.ToLower(b.RawPartitionUUID), b.PreparationUID} {
		if seen[i][identity] {
			return false
		}
		seen[i][identity] = true
	}
	return true
}
