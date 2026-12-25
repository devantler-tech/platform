package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

type pairedReplayInputs struct {
	UID    string `json:"uid"`
	SHA256 string `json:"sha256"`
}

func (input pairedReplayInputs) valid(binding pairedRestoreBinding) bool {
	return pairedReplaySHA256.MatchString(input.SHA256) &&
		distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, binding.Portal.UID,
			binding.Identity.UID, binding.PortalService.UID, binding.IdentityService.UID, input.UID)
}

func (k client) matchesPairedReplayInputs(binding pairedRestoreBinding, input pairedReplayInputs) bool {
	return k.pairedReplayInputSecret(binding, input) != nil
}

func (k client) matchesPairedReplayJournal(launch pairedReplayLaunch) bool {
	secret := k.pairedReplayInputSecret(launch.Binding, launch.Inputs)
	var journal fixtureReplayJournal
	return secret != nil && readPairedRestoreInput(strings.NewReader(decodedFixtureSecret(secret, "journal.json")), &journal) &&
		journal.Account == launch.JournalAccount && journal.matchesScope(launch.Binding.Run, launch.JournalScope)
}

func (k client) pairedReplayInputSecret(binding pairedRestoreBinding, input pairedReplayInputs) object {
	if !input.valid(binding) {
		return nil
	}
	ns := pairedRestoreNamespace + binding.Run
	live, err := k.get(ns, "secrets", pairedReplaySecret)
	if err != nil {
		return nil
	}
	data, _ := live["data"].(object)
	if len(data) != len(pairedReplayInputFiles) {
		return nil
	}
	for _, name := range pairedReplayInputFiles {
		decoded, err := base64.StdEncoding.Strict().DecodeString(str(data, name))
		if err != nil || len(decoded) == 0 {
			return nil
		}
	}
	raw, err := json.Marshal(data)
	if err != nil || pairedPolicyDigest(raw) != input.SHA256 {
		return nil
	}
	expected := pairedFixtureSecret(binding, ns, pairedReplaySecret, "Opaque", nil)
	expected["data"] = data
	if !matchesFixtureSecret(expected, live, binding, ns, input.UID) {
		return nil
	}
	return live
}
