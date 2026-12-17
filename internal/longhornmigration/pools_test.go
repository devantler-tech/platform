package longhornmigration

import (
	"encoding/json"
	"strings"
	"testing"
)

func sourceFixture() []byte {
	return []byte(`{"spec":{"cluster":{"controlPlanes":3,"workers":3,"autoscaler":{"node":{"maxNodesTotal":9,"pools":[{"name":"autoscale-longhorn-v1","serverType":"cpx42","location":"fsn1","min":2,"max":2,"labels":{"storage.platform.devantler.tech/migration-pool":"v1"}},{"name":"autoscale-longhorn-v2","serverType":"cpx42","location":"fsn1","min":1,"max":1,"labels":{"storage.platform.devantler.tech/migration-pool":"v2"}}]}}},"provider":{"hetzner":{"serverLimit":10}}}}`)
}

func TestConfiguredPoolsAcceptTheReviewedFixedPools(t *testing.T) {
	pools, err := ConfiguredPools(sourceFixture())
	if err != nil {
		t.Fatal(err)
	}
	if pools["v1"] != (Pool{Name: "autoscale-longhorn-v1", Role: "v1", ServerType: "cpx42", Count: 2}) ||
		pools["v2"] != (Pool{Name: "autoscale-longhorn-v2", Role: "v2", ServerType: "cpx42", Count: 1}) {
		t.Fatalf("reviewed pools misread: %+v", pools)
	}
}

func TestConfiguredPoolsRefuseARemovedFixedMinimum(t *testing.T) {
	var cfg Object
	if err := json.Unmarshal(sourceFixture(), &cfg); err != nil {
		t.Fatal(err)
	}
	pools := value(cfg, "spec", "cluster", "autoscaler", "node", "pools").([]any)
	pools[0].(Object)["min"] = float64(0)
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ConfiguredPools(b); err == nil {
		t.Fatal("a zero-minimum pool was accepted")
	}
}

func TestConfiguredPoolsRefuseChangedHardwareOrLocation(t *testing.T) {
	for _, change := range [][2]string{{`"serverType":"cpx42"`, `"serverType":"cpx52"`}, {`"location":"fsn1"`, `"location":"nbg1"`}} {
		for _, name := range []string{"autoscale-longhorn-v1", "autoscale-longhorn-v2"} {
			prefix := `"name":"` + name + `",`
			source := strings.Replace(string(sourceFixture()), prefix+`"serverType":"cpx42","location":"fsn1"`, prefix+strings.Replace(`"serverType":"cpx42","location":"fsn1"`, change[0], change[1], 1), 1)
			if source == string(sourceFixture()) {
				t.Fatalf("fixture for %s did not change", name)
			}
			if _, err := ConfiguredPools([]byte(source)); err == nil {
				t.Fatalf("%s accepted %s", name, change[1])
			}
		}
	}
}

// The autoscaler names a node "<pool>-%x" of a random 63-bit number, which is not
// zero-padded, so about one node in eight has fewer than 16 hex digits.
func TestVerifyNodeAcceptsAnUnpaddedAutoscalerSuffix(t *testing.T) {
	pool := Pool{Name: "autoscale-longhorn-v1", Role: "v1", ServerType: "cpx42", Count: 2}
	node := func(name string) Object {
		var n Object
		if err := json.Unmarshal([]byte(`{"metadata":{"name":"`+name+`","uid":"u","resourceVersion":"1","labels":{"`+PoolLabel+`":"v1","ksail.io/autoscaled":"true","node.kubernetes.io/instance-type":"cpx42"}},"spec":{"providerID":"hcloud://1"},"status":{"nodeInfo":{"systemUUID":"s"},"conditions":[{"type":"Ready","status":"True"}]}}`), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, name := range []string{"autoscale-longhorn-v1-7fedcba987654321", "autoscale-longhorn-v1-123456789abcdef", "autoscale-longhorn-v1-7"} {
		if err := VerifyNode(node(name), pool); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}
	for _, name := range []string{"autoscale-longhorn-v1-", "autoscale-longhorn-v1-0123456789abcdef0", "autoscale-longhorn-v1-123456789ABCDEF", "autoscale-longhorn-v2-7fedcba987654321"} {
		if VerifyNode(node(name), pool) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
