package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

type roleStoreBinding struct {
	Agent  string `json:"agent"`
	Role   string `json:"role"`
	Origin string `json:"origin"`
}

func resolveRoleStore(attributes, configuration string) (roleStoreBinding, error) {
	// Both native kagent adapters stamp the compiled identity on the child.
	// This selects a destination. The Agent's egress policy grants access.
	var agentID string
	for field := range strings.SplitSeq(attributes, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		if key != "gen_ai.main_agent.id" {
			continue
		}
		decoded, err := url.PathUnescape(value)
		if err != nil || decoded == "" || agentID != "" {
			return roleStoreBinding{}, errors.New("invalid or ambiguous compiled agent identity")
		}
		agentID = decoded
	}
	if agentID == "" {
		return roleStoreBinding{}, errors.New("compiled agent identity is missing")
	}

	var bindings []roleStoreBinding
	if err := json.Unmarshal([]byte(configuration), &bindings); err != nil || len(bindings) == 0 || len(bindings) > 2 {
		return roleStoreBinding{}, errors.New("invalid role store bindings")
	}
	agents := make(map[string]bool, len(bindings))
	roles := make(map[string]bool, len(bindings))
	origins := make(map[string]bool, len(bindings))
	var selected roleStoreBinding
	for _, binding := range bindings {
		namespace, name, qualified := strings.Cut(binding.Agent, "/")
		if !qualified || namespace == "" || name == "" || strings.Contains(name, "/") ||
			(binding.Role != "agentic-engineer" && binding.Role != "agent-improver") {
			return roleStoreBinding{}, errors.New("role store binding requires a qualified agent and a known role")
		}
		origin, err := parseStoreOrigin(binding.Origin)
		if err != nil || origin.Port() == "" {
			return roleStoreBinding{}, errors.New("role store binding requires a valid origin with an explicit port")
		}
		// Treat a trailing slash as the same origin.
		originKey := origin.Scheme + "://" + strings.ToLower(origin.Host)
		if agents[binding.Agent] || roles[binding.Role] || origins[originKey] {
			return roleStoreBinding{}, errors.New("role store bindings must use distinct identities, roles, and origins")
		}
		agents[binding.Agent], roles[binding.Role], origins[originKey] = true, true, true
		if binding.Agent == agentID {
			selected = binding
		}
	}
	if selected.Agent == "" {
		return roleStoreBinding{}, errors.New("compiled agent has no role store binding")
	}
	return selected, nil
}
