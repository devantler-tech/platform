package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
)

// One harness can serve two providers, each with an Agent per role, or one
// provider with further Engineers.
const maxRoleStoreBindings = 4

// Agents without a role are bound beside them: KTurbine's four and the mail reader.
const maxBindingsWithoutRole = 5

type roleStoreBinding struct {
	Agent string `json:"agent"`
	// An Agent without a role leaves out both the role and its store, and names
	// only a sign-in. Its runs restore no memory and leave no record.
	Role   string `json:"role,omitempty"`
	Origin string `json:"origin,omitempty"`
	// SignIn names the store of the sign-in a Codex run uses when its provider
	// signs in with a ChatGPT plan instead of an API key. Every Agent of that
	// provider names the same store, so one run at a time holds the sign-in.
	SignIn string `json:"signIn,omitempty"`
}

// compiledAgentID is the Agent's identity, namespace/name, which both native
// kagent adapters stamp on the child.
func compiledAgentID(attributes string) (string, error) {
	var agentID string
	for field := range strings.SplitSeq(attributes, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		if key != "gen_ai.main_agent.id" {
			continue
		}
		decoded, err := url.PathUnescape(value)
		if err != nil || decoded == "" || agentID != "" {
			return "", errors.New("invalid or ambiguous compiled agent identity")
		}
		agentID = decoded
	}
	if agentID == "" {
		return "", errors.New("compiled agent identity is missing")
	}
	return agentID, nil
}

func resolveRoleStore(attributes, configuration string) (roleStoreBinding, error) {
	// The identity selects a destination. The Agent's egress policy grants access.
	agentID, err := compiledAgentID(attributes)
	if err != nil {
		return roleStoreBinding{}, err
	}

	// A misspelt field would drop a sign-in silently, so the table has no
	// field it does not know.
	var bindings []roleStoreBinding
	decoder := json.NewDecoder(strings.NewReader(configuration))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bindings); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		len(bindings) == 0 {
		return roleStoreBinding{}, errors.New("invalid role store bindings")
	}
	var written []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(configuration), &written); err != nil {
		return roleStoreBinding{}, errors.New("invalid role store bindings")
	}
	// Every provider's Agent of a role shares the role's store, and no two
	// roles share one. A numbered Agent works beside the first one of its role, so
	// it has a store of its own. A sign-in store is never a role's store.
	agents := make(map[string]bool, len(bindings))
	roleStores := make(map[string]string, 2)
	storeRoles := make(map[string]string, 2)
	signIns := make(map[string]bool, 1)
	var selected roleStoreBinding
	withRole, withoutRole := 0, 0
	for i, binding := range bindings {
		// Only a role that is left out means an Agent without one. An empty one is a mistake.
		for key := range written[i] {
			if strings.EqualFold(key, "role") && binding.Role == "" {
				return roleStoreBinding{}, errors.New("a binding names an empty role")
			}
		}
		namespace, name, qualified := strings.Cut(binding.Agent, "/")
		if !qualified || namespace == "" || name == "" || strings.Contains(name, "/") ||
			(binding.Role != "" && binding.Role != "agentic-engineer" && binding.Role != "agent-improver") {
			return roleStoreBinding{}, errors.New("role store binding requires a qualified agent and a known role")
		}
		if agents[binding.Agent] {
			return roleStoreBinding{}, errors.New("role store bindings must use distinct identities")
		}
		agents[binding.Agent] = true
		if binding.SignIn != "" {
			signIn, err := storeKey(binding.SignIn)
			if err != nil {
				return roleStoreBinding{}, errors.New("a sign-in store requires a valid origin with an explicit port")
			}
			signIns[signIn] = true
		}
		if binding.Agent == agentID {
			selected = binding
		}
		if binding.Role == "" {
			// A forgotten role or store must not turn into a run without memory.
			if binding.Origin != "" || binding.SignIn == "" {
				return roleStoreBinding{}, errors.New("a binding without a role names a sign-in and no role store")
			}
			withoutRole++
			continue
		}
		withRole++
		store, err := storeKey(binding.Origin)
		if err != nil {
			return roleStoreBinding{}, errors.New("role store binding requires a valid origin with an explicit port")
		}
		holder := binding.Role + agentNumber(name)
		if other, known := storeRoles[store]; known && other != holder {
			return roleStoreBinding{}, errors.New("role store bindings must give each role and each numbered Agent its own store")
		}
		if known, bound := roleStores[holder]; bound && known != store {
			return roleStoreBinding{}, errors.New("role store bindings must give a role one store")
		}
		roleStores[holder], storeRoles[store] = store, holder
	}
	if withRole > maxRoleStoreBindings || withoutRole > maxBindingsWithoutRole {
		return roleStoreBinding{}, errors.New("too many role store bindings")
	}
	for signIn := range signIns {
		if _, isRoleStore := storeRoles[signIn]; isRoleStore {
			return roleStoreBinding{}, errors.New("a sign-in store must not be a role's store")
		}
	}
	if selected.Agent == "" {
		return roleStoreBinding{}, errors.New("compiled agent has no role store binding")
	}
	return selected, nil
}

// agentNumber is the number of a further Agent on the same provider, such as "-2"
// in agentic-engineer-claude-subscription-2, or nothing for the first one.
func agentNumber(name string) string {
	if n := len(name) - 2; n > 0 && name[n] == '-' && name[n+1] >= '2' && name[n+1] <= '9' {
		return name[n:]
	}
	return ""
}

// storeKey treats a trailing slash and the host's case as the same origin.
func storeKey(address string) (string, error) {
	origin, err := parseStoreOrigin(address)
	if err != nil || origin.Port() == "" {
		return "", errors.New("invalid store origin")
	}
	return origin.Scheme + "://" + strings.ToLower(origin.Host), nil
}

// resolvedBinding is what --resolve-binding prints for the harness wrappers:
// the role and its store, then the sign-in store when the binding names one.
// Without a role, both are "-", which no wrapper takes for a role.
func resolvedBinding(binding roleStoreBinding) string {
	if binding.Role == "" {
		return "- - " + binding.SignIn
	}
	if binding.SignIn == "" {
		return binding.Role + " " + binding.Origin
	}
	return binding.Role + " " + binding.Origin + " " + binding.SignIn
}
