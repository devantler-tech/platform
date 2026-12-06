package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
)

type verifiedToolActor struct{}

type verifiedToolSession struct {
	agent, session, uid, revision string
}

func newMemoryActorGate(resolver actorauth.Resolver, verify actorauth.Verifier, bindings []actorauth.Binding, next http.Handler) (http.Handler, error) {
	if resolver == nil || verify == nil || next == nil || len(bindings) == 0 {
		return nil, errors.New("shared memory requires an Actor resolver, audience verifier and explicit bindings")
	}
	approved := slices.Clone(bindings)
	for _, binding := range approved {
		if !binding.Valid() {
			return nil, errors.New("a shared memory binding lacks the Agent identity or revision")
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.EscapedPath() != "/mcp" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if len(r.Header.Values("Mcp-Session-Id")) != 0 || len(r.Header.Values("Origin")) != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		lookup, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		identity := actorauth.Resolve(lookup, resolver, verify, strings.TrimPrefix(auth[0], "Bearer "))
		cancel()
		if !slices.ContainsFunc(approved, func(binding actorauth.Binding) bool { return binding.Matches(identity) }) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		actor := identity.GetAgent()
		session := &verifiedToolSession{
			agent:    actor.GetNamespace() + "/" + actor.GetName(),
			session:  identity.GetSessionId(),
			uid:      actor.GetUid(),
			revision: identity.GetRuntimeRevision(),
		}
		request := r.Clone(context.WithValue(r.Context(), verifiedToolActor{}, session))
		request.Header = make(http.Header)
		for _, name := range []string{"Content-Type", "Accept", "MCP-Protocol-Version"} {
			for _, value := range r.Header.Values(name) {
				request.Header.Add(name, value)
			}
		}
		next.ServeHTTP(w, request)
	}), nil
}
