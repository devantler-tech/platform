package main

import (
	"encoding/json"
	"strings"
)

// undeclaredAccount reports an account beside the managed ones. The server makes
// none of its own without an external directory, which the setup clears. The setup
// accepts one, so that a person's second mailbox cannot stop the server; only the
// check reports it.
func undeclaredAccount(raw []byte, managed map[string]string) bool {
	var response struct {
		Methods [][]json.RawMessage `json:"methodResponses"`
	}
	if json.Unmarshal(raw, &response) != nil || len(response.Methods) != 13 {
		return true
	}
	// Each managed ID is one of the census's own, which are unique.
	accounts, err := receivingObjects(response.Methods[9:11], "Account", "accounts")
	return err != nil || len(accounts) != len(managed)
}

// managedAccountIDs binds password updates to the complete non-secret census.
// A missing account is created explicitly; an upsert must never race into a replacement.
// It also returns the mail domain's stored ID, or "" when the domain does not exist yet.
func managedAccountIDs(raw []byte, v inputs) (map[string]string, string, error) {
	profile, err := schemaFor(v.RuntimeVersion)
	if err != nil {
		return nil, "", err
	}
	var response struct {
		Methods [][]json.RawMessage `json:"methodResponses"`
	}
	if len(raw) > 65536 || json.Unmarshal(raw, &response) != nil || len(response.Methods) != 13 || validateDomains(response.Methods[5:7]) != nil {
		return nil, "", errConfiguration
	}
	var domains struct {
		List []struct {
			ID, Name string
			Aliases  map[string]bool
		} `json:"list"`
	}
	if json.Unmarshal(response.Methods[6][1], &domains) != nil {
		return nil, "", errConfiguration
	}
	knownDomains := map[string]bool{}
	target := ""
	for _, domain := range domains.List {
		knownDomains[domain.ID] = true
		if strings.EqualFold(domain.Name, v.Domain) {
			if target != "" || domain.Name != v.Domain {
				return nil, "", errConfiguration
			}
			target = domain.ID
		} else {
			for alias := range domain.Aliases {
				if strings.EqualFold(alias, v.Domain) {
					return nil, "", errConfiguration
				}
			}
		}
	}
	accounts, err := receivingObjects(response.Methods[9:11], "Account", "accounts")
	if err != nil {
		return nil, "", errConfiguration
	}
	wanted := map[string]bool{v.Administrator: true, v.Maintainer: true, v.Agent: true}
	if v.portalBookingAccount {
		wanted[portalBookingName] = true
	}
	if v.bookkeeperSandboxMailbox {
		wanted[bookkeeperSandboxName] = true
	}
	if v.AgentPreviousName != "" {
		wanted[v.AgentPreviousName] = true
	}
	ids := map[string]string{}
	for _, account := range accounts {
		name, nameOK := account["name"].(string)
		id, idOK := account["id"].(string)
		domainValue, domainPresent := account["domainId"]
		domain, domainOK := domainValue.(string)
		if !nameOK || name == "" || !idOK || id == "" || len(id) > 128 || strings.HasPrefix(id, "#") || !domainPresent || domainValue != nil && (!domainOK || !knownDomains[domain]) {
			return nil, "", errConfiguration
		}
		managed := wanted[strings.ToLower(name)]
		if managed {
			if !wanted[name] || target == "" || domain != target || account["@type"] != "User" || ids[name] != "" {
				return nil, "", errConfiguration
			}
			if name == portalBookingName && v.portalBookingAccount && account["description"] != portalBookingDescription {
				return nil, "", errConfiguration
			}
			if name == bookkeeperSandboxName && v.bookkeeperSandboxMailbox && account["description"] != bookkeeperSandboxDescription {
				return nil, "", errConfiguration
			}
			ids[name] = id
		}
		aliases, err := canonicalReceivingAliasesFor(account["aliases"], profile.aliasEnabled)
		if err != nil {
			return nil, "", errConfiguration
		}
		if managed && len(aliases) > 0 &&
			(name == portalBookingName && v.portalBookingAccount || name == bookkeeperSandboxName && v.bookkeeperSandboxMailbox) {
			return nil, "", errConfiguration
		}
		for _, alias := range aliases {
			promoted := v.AgentPreviousName != "" && managed && name == v.AgentPreviousName && alias.Name == v.Agent
			retained := v.AgentPreviousName != "" && managed && name == v.Agent && alias.Name == v.AgentPreviousName &&
				len(v.AgentAliases) == 1 && v.AgentAliases[0] == alias.Name
			if !knownDomains[alias.Domain] || (alias.Domain == target && wanted[alias.Name] &&
				(!managed || alias.Name != name) && !promoted && !retained) {
				return nil, "", errConfiguration
			}
		}
	}
	if previous := ids[v.AgentPreviousName]; previous != "" {
		if ids[v.Agent] != "" {
			return nil, "", errConfiguration
		}
		ids[v.Agent] = previous
		delete(ids, v.AgentPreviousName)
	}
	return ids, target, nil
}
