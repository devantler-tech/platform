// Package velerotransfer_test runs the Velero transfer-pod scheduling policy
// through the Kubernetes admission engine's own CEL compiler and JSON patcher.
// The input pod has the shape Velero v1.18.4 creates in
// pkg/exposer/pod_volume.go (createHostingPod), after API defaulting.
package velerotransfer_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	registration "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"
)

const (
	policyName  = "velero-pod-volume-backup-scheduling"
	nodeAgentSA = "system:serviceaccount:velero:velero-server"
	sourceNode  = "worker-2"
	pvbName     = "daily-full-20261206021700-abcde"
)

var (
	podGVK = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

func manifest(t *testing.T, file string, out any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "k8s/providers/hetzner/infrastructure/controllers/velero", file))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(raw, out); err != nil {
		t.Fatal(err)
	}
}

// transferPod mirrors the pod Velero's node-agent creates for one
// PodVolumeBackup on a Linux node: bound by name to the source pod's node,
// with one required node-affinity term that only excludes Windows nodes.
func transferPod() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      pvbName,
			"namespace": "velero",
			"labels":    map[string]any{"velero.io/pod-volume-backup": pvbName},
			"ownerReferences": []any{map[string]any{
				"apiVersion": "velero.io/v1", "kind": "PodVolumeBackup", "name": pvbName,
				"uid": "11111111-1111-4111-8111-111111111111", "controller": true,
			}},
		},
		"spec": map[string]any{
			"nodeName":           sourceNode,
			"schedulerName":      "default-scheduler",
			"serviceAccountName": "velero-server",
			"restartPolicy":      "Never",
			"os":                 map[string]any{"name": "linux"},
			"affinity": map[string]any{"nodeAffinity": map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
					"nodeSelectorTerms": []any{map[string]any{
						"matchExpressions": []any{map[string]any{
							"key": "kubernetes.io/os", "operator": "NotIn", "values": []any{"windows"},
						}},
					}},
				},
			}},
			"containers": []any{map[string]any{
				"name":            "11111111-1111-4111-8111-111111111111",
				"image":           "velero/velero:v1.18.4",
				"imagePullPolicy": "Never",
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "5m", "memory": "8Mi"},
					"limits":   map[string]any{"cpu": "500m", "memory": "1Gi"},
				},
				"volumeMounts": []any{map[string]any{
					"name": "11111111-1111-4111-8111-111111111111", "mountPath": "/11111111-1111-4111-8111-111111111111",
					"mountPropagation": "HostToContainer",
				}},
			}},
			"volumes": []any{map[string]any{
				"name": "11111111-1111-4111-8111-111111111111",
				"hostPath": map[string]any{
					"path": "/var/lib/kubelet/pods/22222222-2222-4222-8222-222222222222/volumes/kubernetes.io~csi/pvc-1/mount",
				},
			}},
		},
	}}
}

type policyRunner struct {
	matcher  matchconditions.Matcher
	compiler *plugincel.CompositedCompiler
	mutation plugincel.MutatingEvaluator
}

func loadPolicy(t *testing.T) (registration.MutatingAdmissionPolicy, registration.MutatingAdmissionPolicyBinding, policyRunner) {
	t.Helper()
	var policy registration.MutatingAdmissionPolicy
	manifest(t, "mutating-admission-policy-"+policyName+".yaml", &policy)
	var binding registration.MutatingAdmissionPolicyBinding
	manifest(t, "mutating-admission-policy-binding-"+policyName+".yaml", &binding)

	compiler, err := plugincel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	if err != nil {
		t.Fatal(err)
	}
	expressions := make([]plugincel.ExpressionAccessor, 0, len(policy.Spec.MatchConditions))
	for _, condition := range policy.Spec.MatchConditions {
		item := matchconditions.MatchCondition(condition)
		expressions = append(expressions, &item)
	}
	matcher := matchconditions.NewMatcher(compiler.CompileCondition(expressions, plugincel.OptionalVariableDeclarations{}, environment.StoredExpressions),
		policy.Spec.FailurePolicy, "mutating", "policy", policy.Name)
	if len(policy.Spec.Mutations) != 1 || policy.Spec.Mutations[0].JSONPatch == nil {
		t.Fatal("the policy must carry exactly one JSON patch")
	}
	mutation := compiler.CompileMutatingEvaluator(&patch.JSONPatchCondition{Expression: policy.Spec.Mutations[0].JSONPatch.Expression},
		plugincel.OptionalVariableDeclarations{HasPatchTypes: true}, environment.StoredExpressions)
	return policy, binding, policyRunner{matcher: matcher, compiler: compiler, mutation: mutation}
}

func (r policyRunner) admit(t *testing.T, pod *unstructured.Unstructured, creator string) (bool, *unstructured.Unstructured) {
	t.Helper()
	a := admission.NewAttributesRecord(pod, nil, podGVK, pod.GetNamespace(), pod.GetName(), podGVR, "", admission.Create,
		&metav1.CreateOptions{}, false, &user.DefaultInfo{Name: creator})
	v := &admission.VersionedAttributes{Attributes: a, VersionedKind: podGVK, VersionedObject: admission.NewLazyObject(pod)}
	result := r.matcher.Match(context.Background(), v, nil, nil)
	if result.Error != nil {
		t.Fatalf("match error: %v", result.Error)
	}
	if !result.Matches {
		return false, nil
	}
	out, err := patch.NewJSONPatcher(r.mutation).Patch(r.compiler.CreateContext(context.Background()),
		patch.Request{MatchedResource: podGVR, VersionedAttributes: v, ObjectInterfaces: admission.NewObjectInterfacesFromScheme(runtime.NewScheme())},
		celconfig.RuntimeCELCostBudget)
	if err != nil {
		t.Fatalf("patch error: %v", err)
	}
	patched, ok := out.(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("patched object has type %T, want *unstructured.Unstructured", out)
	}
	return true, patched
}

func TestPolicyIsScopedAndFailsOpenToVeleroDefault(t *testing.T) {
	policy, binding, _ := loadPolicy(t)
	scope := registration.NamespacedScope
	exact := registration.Exact
	wantMatch := &registration.MatchResources{
		MatchPolicy: &exact,
		ResourceRules: []registration.NamedRuleWithOperations{{
			RuleWithOperations: registration.RuleWithOperations{
				Operations: []registration.OperationType{registration.Create},
				Rule:       registration.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}, Scope: &scope},
			},
		}},
	}
	wantBinding := &registration.MatchResources{
		MatchPolicy:       &exact,
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "velero"}},
	}
	// Ignore keeps Velero's own behaviour if the policy cannot run, instead of
	// refusing every transfer pod. Never: nothing else should re-pin the pod.
	if policy.Name != policyName || binding.Name != policyName || binding.Spec.PolicyName != policyName || binding.Spec.ParamRef != nil ||
		!reflect.DeepEqual(policy.Spec.MatchConstraints, wantMatch) || !reflect.DeepEqual(binding.Spec.MatchResources, wantBinding) ||
		policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != registration.Ignore ||
		policy.Spec.ReinvocationPolicy != registration.NeverReinvocationPolicy || len(policy.Spec.Variables) != 0 {
		t.Fatal("the policy must match only pod creation in the velero namespace, fall back to Velero's pod, and never reinvoke")
	}
}

func TestTransferPodWaitsForTheSchedulerOnItsSourceNode(t *testing.T) {
	_, _, runner := loadPolicy(t)

	// The unchanged pod is bound by name: the kubelet admits or refuses it
	// at once, and Velero cancels the volume backup on a refusal (#4723).
	if transferPod().Object["spec"].(map[string]any)["nodeName"] != sourceNode {
		t.Fatal("the fixture must start as Velero creates it, bound by node name")
	}

	for _, test := range []struct {
		name            string
		tolerations     []any
		wantTolerations []any
	}{
		{"no tolerations", nil, []any{map[string]any{"operator": "Exists", "effect": "NoSchedule"}}},
		{"node-agent tolerations kept", []any{map[string]any{"key": "example.com/storage", "operator": "Exists", "effect": "NoExecute"}},
			[]any{
				map[string]any{"key": "example.com/storage", "operator": "Exists", "effect": "NoExecute"},
				map[string]any{"operator": "Exists", "effect": "NoSchedule"},
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod := transferPod()
			if test.tolerations != nil {
				pod.Object["spec"].(map[string]any)["tolerations"] = test.tolerations
			}
			matched, patched := runner.admit(t, pod, nodeAgentSA)
			if !matched {
				t.Fatal("the policy must match Velero's transfer pod")
			}

			want := transferPod()
			spec := want.Object["spec"].(map[string]any)
			delete(spec, "nodeName")
			spec["tolerations"] = test.wantTolerations
			term := spec["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)[0].(map[string]any)
			term["matchFields"] = []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{sourceNode}}}
			if !reflect.DeepEqual(patched.Object, want.Object) {
				got, _ := yaml.Marshal(patched.Object)
				t.Fatalf("unexpected patched pod:\n%s", got)
			}

			// The result must still be a well-formed Pod that only the scheduler
			// can place, and only on the source node.
			var typed corev1.Pod
			if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(patched.Object, &typed, true); err != nil {
				t.Fatal(err)
			}
			terms := typed.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			if typed.Spec.NodeName != "" || len(terms) != 1 || len(terms[0].MatchFields) != 1 ||
				!reflect.DeepEqual(terms[0].MatchFields[0], corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{sourceNode}}) ||
				typed.Spec.PriorityClassName != "" || typed.Spec.Containers[0].Resources.Requests.Memory().String() != "8Mi" {
				t.Fatalf("the pod must wait for the scheduler on %s without new priority or smaller requests: %+v", sourceNode, typed.Spec)
			}
		})
	}
}

func TestOtherPodsAreLeftAlone(t *testing.T) {
	_, _, runner := loadPolicy(t)
	spec := func(p *unstructured.Unstructured) map[string]any { return p.Object["spec"].(map[string]any) }
	terms := func(p *unstructured.Unstructured) []any {
		return spec(p)["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	}
	for _, test := range []struct {
		name    string
		creator string
		edit    func(*unstructured.Unstructured)
	}{
		{"another creator", "system:admin", func(*unstructured.Unstructured) {}},
		{"another namespace", nodeAgentSA, func(p *unstructured.Unstructured) { p.SetNamespace("default") }},
		{"no labels", nodeAgentSA, func(p *unstructured.Unstructured) { p.SetLabels(nil) }},
		{"label for another backup", nodeAgentSA, func(p *unstructured.Unstructured) {
			p.SetLabels(map[string]string{"velero.io/pod-volume-backup": "other"})
		}},
		{"data mover pod", nodeAgentSA, func(p *unstructured.Unstructured) {
			p.SetLabels(map[string]string{"velero.io/data-upload": pvbName})
		}},
		{"another owner kind", nodeAgentSA, func(p *unstructured.Unstructured) {
			p.Object["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)["kind"] = "DataUpload"
		}},
		{"two owners", nodeAgentSA, func(p *unstructured.Unstructured) {
			owners := p.Object["metadata"].(map[string]any)["ownerReferences"].([]any)
			p.Object["metadata"].(map[string]any)["ownerReferences"] = append(owners, owners[0])
		}},
		{"not a controller owner", nodeAgentSA, func(p *unstructured.Unstructured) {
			p.Object["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)["controller"] = false
		}},
		{"not bound to a node", nodeAgentSA, func(p *unstructured.Unstructured) { delete(spec(p), "nodeName") }},
		{"another scheduler", nodeAgentSA, func(p *unstructured.Unstructured) { spec(p)["schedulerName"] = "other" }},
		{"no affinity", nodeAgentSA, func(p *unstructured.Unstructured) { delete(spec(p), "affinity") }},
		{"two affinity terms", nodeAgentSA, func(p *unstructured.Unstructured) {
			t := terms(p)
			spec(p)["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"] = append(t, t[0])
		}},
		{"term already has fields", nodeAgentSA, func(p *unstructured.Unstructured) {
			terms(p)[0].(map[string]any)["matchFields"] = []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{"other"}}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod := transferPod()
			test.edit(pod)
			if matched, _ := runner.admit(t, pod, test.creator); matched {
				t.Fatal("the policy must leave this pod as its creator made it")
			}
		})
	}
}
