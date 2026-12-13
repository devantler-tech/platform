package main

import (
	"maps"
	"strings"
)

const (
	cnpgProofHibernationRequested    = "hibernation-requested"
	cnpgProofFencesBound             = "reference-fences-bound"
	cnpgProofReclaimRequested        = "reclaim-policy-requested"
	cnpgProofStorageRemovalRequested = "storage-removal-requested"
	cnpgProofStorageRemoved          = "storage-removed"
	cnpgProofRetirementComplete      = "complete"
)

type cnpgProofRetirementProgress struct {
	Run, Source, Digest, Phase string
	Fences                     map[string]benchmarkFenceReceipt
	FencePending               string
}

func validCNPGProofRetirementProgress(scope cnpgProofRetirementScope, p cnpgProofRetirementProgress) bool {
	if !validBenchmarkOwner(p.Run, p.Source) || p.Run == scope.record.Run ||
		(scope.record.Executor != nil && p.Run == scope.record.Executor.Run) ||
		!seedSHA256.MatchString(p.Digest) || p.Digest != scope.digest {
		return false
	}
	partial := p.Phase == cnpgProofHibernationRequested
	switch p.Phase {
	case cnpgProofHibernationRequested, cnpgProofFencesBound, cnpgProofReclaimRequested,
		cnpgProofStorageRemovalRequested, cnpgProofStorageRemoved, cnpgProofRetirementComplete:
	default:
		return false
	}
	if len(p.Fences) > 2 || (!partial && (len(p.Fences) != 2 || p.FencePending != "")) {
		return false
	}
	if p.FencePending != "" {
		kind, name, ok := strings.Cut(p.FencePending, "/")
		existing := p.Fences[name]
		if !ok || !cnpgProofFenceName(scope, name) ||
			(kind == "policy" && existing != (benchmarkFenceReceipt{})) ||
			(kind == "binding" && (existing.PolicyUID == "" || existing.BindingUID != "")) ||
			(kind != "policy" && kind != "binding") {
			return false
		}
	}
	seen := map[string]bool{}
	for name, fence := range p.Fences {
		if !cnpgProofFenceName(scope, name) || fence.PolicyUID == "" || (!partial && fence.BindingUID == "") {
			return false
		}
		for _, uid := range []string{fence.PolicyUID, fence.BindingUID} {
			if uid == "" {
				continue
			}
			if !isolationUID.MatchString(uid) || seen[uid] {
				return false
			}
			seen[uid] = true
		}
	}
	return true
}

func cnpgProofFenceName(scope cnpgProofRetirementScope, name string) bool {
	return name == "lh-cnpg-proof-reclaim-pv-"+scope.record.Run ||
		name == "lh-cnpg-proof-reclaim-pvc-"+scope.record.Run
}

func canAdvanceCNPGProofRetirement(scope cnpgProofRetirementScope, from, to cnpgProofRetirementProgress) bool {
	if !validCNPGProofRetirementProgress(scope, from) || !validCNPGProofRetirementProgress(scope, to) ||
		from.Run != to.Run || from.Source != to.Source ||
		from.FencePending != "" || !maps.Equal(from.Fences, to.Fences) {
		return false
	}
	switch from.Phase {
	case cnpgProofHibernationRequested:
		return to.Phase == cnpgProofFencesBound
	case cnpgProofFencesBound:
		return to.Phase == cnpgProofReclaimRequested
	case cnpgProofReclaimRequested:
		return to.Phase == cnpgProofStorageRemovalRequested
	case cnpgProofStorageRemovalRequested:
		return to.Phase == cnpgProofStorageRemoved
	case cnpgProofStorageRemoved:
		return to.Phase == cnpgProofRetirementComplete
	}
	return false
}
