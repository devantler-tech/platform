package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

const (
	bare       = "version: v1alpha1\nmachine:\n  type: worker\n"
	machine    = bare + "  registries:\n    config:\n      ghcr.io:\n        auth:\n          username: private-user\n          password: private-value\n"
	certOnly   = bare + "  registries:\n    config:\n      ghcr.io:\n        tls:\n          insecureSkipVerify: true\n"
	mirrored   = bare + "  registries:\n    mirrors:\n      ghcr.io:\n        endpoints: [https://mirror.test]\n"
	document   = bare + "---\napiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: private-user\npassword: private-value\n"
	elsewhere  = bare + "---\napiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: registry.test\nusername: private-user\npassword: private-value\n"
	otherBlock = bare + "  registries:\n    config:\n      registry.test:\n        auth:\n          username: private-user\n          password: private-value\n"
)

func load(t *testing.T, raw string) config.Provider {
	t.Helper()

	provider, err := configloader.NewFromBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}

	return provider
}

func TestInspectFindsEachFormOfALogin(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want finding
	}{
		"no login":                   {bare, finding{}},
		"older block":                {machine, finding{machine: true}},
		"document":                   {document, finding{document: true}},
		"certificate settings alone": {certOnly, finding{}},
		"mirror without a login":     {mirrored, finding{mirror: true}},
		"document of another":        {elsewhere, finding{other: true}},
		"older block of another":     {otherBlock, finding{other: true}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := inspect(load(t, tc.raw)); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReportPrintsNoValueAndNoError(t *testing.T) {
	read := func(_ context.Context, address, id string) (config.Provider, error) {
		switch {
		case address == "192.0.2.1" && id == configresource.ActiveID:
			return load(t, machine), nil
		case address == "192.0.2.1":
			return load(t, document), nil
		default:
			return nil, errors.New("private-value")
		}
	}

	var out strings.Builder

	status := report(context.Background(), []node{{"a", "192.0.2.1"}, {"b", "192.0.2.2"}}, read, &out)
	want := "a active machine=yes document=no mirror=no other=no\n" +
		"a persistent machine=no document=yes mirror=no other=no\n" +
		"b active unknown\nb persistent unknown\n"

	if out.String() != want || status != 3 {
		t.Errorf("status %d, output:\n%s", status, out.String())
	}

	if status := report(context.Background(), []node{{"a", "192.0.2.1"}}, read, &out); status != 0 {
		t.Errorf("a login that was found gives status %d", status)
	}
}

func TestNodesRefusesAnIncompleteList(t *testing.T) {
	got, err := nodes([]byte(`{"items":[
		{"metadata":{"name":"b"},"status":{"addresses":[{"type":"Hostname","address":"b"},{"type":"InternalIP","address":"192.0.2.2"}]}},
		{"metadata":{"name":"a"},"status":{"addresses":[{"type":"InternalIP","address":"192.0.2.1"}]}}]}`))
	if err != nil || len(got) != 2 || got[0] != (node{"a", "192.0.2.1"}) || got[1] != (node{"b", "192.0.2.2"}) {
		t.Errorf("got %v, %v", got, err)
	}

	for _, raw := range []string{"", "{}", `{"items":[{"metadata":{"name":"a"}}]}`} {
		if _, err := nodes([]byte(raw)); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
}
