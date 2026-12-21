package main

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// receivingAliasesFor renders only the selected native alias representation.
func receivingAliasesFor(names []string, domain, enabledField string) map[string]any {
	aliases := make(map[string]any, len(names))
	for i, name := range names {
		aliases[strconv.Itoa(i)] = map[string]any{"name": name, "domainId": domain, enabledField: true, "description": nil}
	}
	return aliases
}

type receivingAlias struct {
	Name, Domain string
	Enabled      bool
	Description  any
}

// Native List<EmailAlias> is a numeric-keyed object. Its ordering is not an
// address identity, but every entry and native field must be accounted for.
func canonicalReceivingAliasesFor(raw any, enabledField string) ([]receivingAlias, error) {
	entries, ok := raw.(map[string]any)
	if !ok || len(entries) > 16 {
		return nil, errConfiguration
	}
	aliases := make([]receivingAlias, 0, len(entries))
	seen := map[string]bool{}
	for i := 0; i < len(entries); i++ {
		entry, ok := entries[strconv.Itoa(i)].(map[string]any)
		if !ok || len(entry) != 4 {
			return nil, errConfiguration
		}
		name, nok := entry["name"].(string)
		domain, dok := entry["domainId"].(string)
		enabled, eok := entry[enabledField].(bool)
		description, present := entry["description"]
		if !nok || !localPattern.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") || !dok || domain == "" || !eok || !present {
			return nil, errConfiguration
		}
		if description != nil {
			if _, ok := description.(string); !ok {
				return nil, errConfiguration
			}
		}
		key := domain + "\x00" + name
		if seen[key] {
			return nil, errConfiguration
		}
		seen[key] = true
		aliases = append(aliases, receivingAlias{Name: name, Domain: domain, Enabled: enabled, Description: description})
	}
	sort.Slice(aliases, func(i, j int) bool {
		if aliases[i].Domain == aliases[j].Domain {
			return aliases[i].Name < aliases[j].Name
		}
		return aliases[i].Domain < aliases[j].Domain
	})
	return aliases, nil
}

// receivingAliasesMatch compares complete receiving sets in the desired plan's schema.
func receivingAliasesMatch(want, actual any) bool {
	// Domain aliases are a string-set, whereas Account aliases are EmailAlias
	// objects. Neither collection may silently accept additional identities.
	if entries, ok := want.(map[string]any); ok {
		stringSet := true
		for _, entry := range entries {
			if _, ok := entry.(bool); !ok {
				stringSet = false
				break
			}
		}
		if stringSet {
			return reflect.DeepEqual(want, actual)
		}
	}
	// The desired plan, rather than an untrusted response, selects the schema.
	enabledField := "enabled"
	if entries, ok := want.(map[string]any); ok {
		if first, ok := entries["0"].(map[string]any); ok {
			if _, exists := first["enable"]; exists {
				enabledField = "enable"
			}
		}
	}
	w, err := canonicalReceivingAliasesFor(want, enabledField)
	if err != nil {
		return false
	}
	a, err := canonicalReceivingAliasesFor(actual, enabledField)
	return err == nil && reflect.DeepEqual(w, a)
}

func receivingObjects(methods [][]json.RawMessage, object, tag string) ([]map[string]any, error) {
	if len(methods) != 2 {
		return nil, errConfiguration
	}
	for i, verb := range []string{"query", "get"} {
		var name, callTag string
		if len(methods[i]) != 3 || json.Unmarshal(methods[i][0], &name) != nil || name != "x:"+object+"/"+verb || json.Unmarshal(methods[i][2], &callTag) != nil || callTag != tag+"-"+verb {
			return nil, errConfiguration
		}
	}
	var query struct {
		IDs      []string `json:"ids"`
		Total    *int     `json:"total"`
		Position *int     `json:"position"`
	}
	var get struct {
		List    []map[string]any `json:"list"`
		Missing []string         `json:"notFound"`
	}
	if json.Unmarshal(methods[0][1], &query) != nil || json.Unmarshal(methods[1][1], &get) != nil || query.IDs == nil || query.Total == nil || query.Position == nil || *query.Position != 0 || *query.Total != len(query.IDs) || len(query.IDs) > 16 || get.List == nil || get.Missing == nil || len(get.Missing) != 0 || len(get.List) != len(query.IDs) {
		return nil, errConfiguration
	}
	ids := map[string]bool{}
	for _, id := range query.IDs {
		if id == "" || ids[id] {
			return nil, errConfiguration
		}
		ids[id] = true
	}
	for _, entry := range get.List {
		id, ok := entry["id"].(string)
		if !ok || !ids[id] {
			return nil, errConfiguration
		}
		delete(ids, id)
	}
	if len(ids) != 0 {
		return nil, errConfiguration
	}
	return get.List, nil
}

// receivingAliasesWithin reports whether every alias the maintainer's account
// already holds is one the configuration wants, in exactly the desired form:
// on the mailbox domain, enabled and undescribed. The plan then sets the
// complete desired set, so an approved set can grow (for example when the
// maintainer adds an address to the OpenBao list) and is read back exactly. A
// live alias outside the desired set would be dropped, so it is still refused.
func receivingAliasesWithin(existing []receivingAlias, desired []string, domain, enabledField string) bool {
	want, err := canonicalReceivingAliasesFor(receivingAliasesFor(desired, domain, enabledField), enabledField)
	if err != nil {
		return false
	}
	allowed := make(map[receivingAlias]bool, len(want))
	for _, alias := range want {
		allowed[alias] = true
	}
	for _, alias := range existing {
		if !allowed[alias] {
			return false
		}
	}
	return true
}

// This is called on the fresh census from the exclusively owned recovery
// child, before the first native apply. A standalone plan is only a snapshot;
// the native CLI offers no plan-level revision/ifInState precondition.
func validateRecipientOwnership(raw []byte, v inputs) error {
	profile, err := schemaFor(v.RuntimeVersion)
	if err != nil {
		return err
	}
	managed := map[string][]string{}
	if v.MaintainerAliases != nil {
		managed[v.Maintainer] = v.MaintainerAliases
	}
	if v.AgentAliases != nil || v.AgentPreviousName != "" {
		managed[v.Agent] = v.AgentAliases
	}
	if v.AgentPreviousName != "" {
		// The previous account may already own the new primary address as an alias.
		managed[v.AgentPreviousName] = []string{v.Agent}
	}
	if v.bookkeeperSandboxMailbox {
		managed[bookkeeperSandboxName] = nil
	}
	if len(managed) == 0 {
		return nil
	}
	var response struct {
		Methods [][]json.RawMessage `json:"methodResponses"`
	}
	if len(raw) > 65536 || json.Unmarshal(raw, &response) != nil || len(response.Methods) != 13 {
		return errConfiguration
	}
	var domains struct {
		List []struct {
			ID, Name string
			Aliases  map[string]bool
		} `json:"list"`
	}
	if json.Unmarshal(response.Methods[6][1], &domains) != nil {
		return errConfiguration
	}
	domainIDs := map[string]bool{}
	target := ""
	for _, domain := range domains.List {
		domainIDs[domain.ID] = true
		if strings.EqualFold(domain.Name, v.Domain) {
			if target != "" || domain.Name != v.Domain {
				return errConfiguration
			}
			target = domain.ID
		} else {
			for alias := range domain.Aliases {
				if strings.EqualFold(alias, v.Domain) {
					return errConfiguration
				}
			}
		}
	}
	wanted := map[string]bool{}
	for name, aliases := range managed {
		wanted[name] = true
		for _, alias := range aliases {
			wanted[alias] = true
		}
	}
	retainedAccounts := map[string]bool{}
	for i, object := range []string{"Account", "MailingList"} {
		objects, err := receivingObjects(response.Methods[9+i*2:11+i*2], object, []string{"accounts", "mailing-lists"}[i])
		if err != nil {
			return errConfiguration
		}
		for _, owner := range objects {
			name, ok := owner["name"].(string)
			if !ok || name == "" {
				return errConfiguration
			}
			domainRaw, present := owner["domainId"]
			if !present {
				return errConfiguration
			}
			domain := ""
			if domainRaw != nil {
				var ok bool
				domain, ok = domainRaw.(string)
				if !ok || !domainIDs[domain] {
					return errConfiguration
				}
			}
			canonicalName := strings.ToLower(name)
			desiredAliases, configured := managed[canonicalName]
			retained := target != "" && domain == target && configured
			if retained && (object != "Account" || name != canonicalName || owner["@type"] != "User" || retainedAccounts[name]) {
				return errConfiguration
			}
			if target != "" && domain == target && wanted[canonicalName] && !retained {
				return errConfiguration
			}
			aliases, err := canonicalReceivingAliasesFor(owner["aliases"], profile.aliasEnabled)
			if err != nil {
				return errConfiguration
			}
			if retained {
				retainedAccounts[name] = true
				if len(aliases) > 0 && !receivingAliasesWithin(aliases, desiredAliases, target, profile.aliasEnabled) {
					return errConfiguration
				}
			} else {
				for _, alias := range aliases {
					if !domainIDs[alias.Domain] || target != "" && alias.Domain == target && wanted[alias.Name] {
						return errConfiguration
					}
				}
			}
		}
	}
	if retainedAccounts[v.Agent] && retainedAccounts[v.AgentPreviousName] {
		return errConfiguration
	}
	return nil
}
