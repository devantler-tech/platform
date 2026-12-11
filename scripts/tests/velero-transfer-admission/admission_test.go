// Package velerotransfer_test runs the Velero transfer-pod scheduling policy
// through the Kubernetes admission engine's own CEL compiler and JSON patcher.
// The input pod has the shape Velero v1.18.4 creates in
// pkg/exposer/pod_volume.go (createHostingPod), after API defaulting and the
// DefaultTolerationSeconds admission plugin. Like the API server, the tests
// hand admission a typed Pod and share one versioned object between the match
// conditions and the patch.
//
// CI runs the suite twice: with go.mod, which Renovate keeps on the newest
// Kubernetes libraries, and with production.mod, which pins them to the minor
// release production runs (go test -mod=readonly -modfile=production.mod).
package velerotransfer_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	registration "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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
	pvbUID      = "11111111-1111-4111-8111-111111111111"
)

var (
	podGVK = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

// TestProductionModuleTracksProductionKubernetes keeps production.mod on the
// Kubernetes minor release that ksail.prod.yaml deploys, so a production
// upgrade cannot leave the second run testing an API server nothing runs.
func TestProductionModuleTracksProductionKubernetes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ksail.prod.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Spec struct {
			Cluster struct {
				KubernetesVersion string `json:"kubernetesVersion"`
			} `json:"cluster"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	production := regexp.MustCompile(`^v1\.(\d+)\.\d+$`).FindStringSubmatch(config.Spec.Cluster.KubernetesVersion)
	if production == nil {
		t.Fatalf("ksail.prod.yaml names no Kubernetes v1.x.y release: %q", config.Spec.Cluster.KubernetesVersion)
	}
	modfile, err := os.ReadFile("production.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, library := range []string{"k8s.io/api", "k8s.io/apimachinery", "k8s.io/apiserver"} {
		pinned := regexp.MustCompile(`(?m)^\s+`+regexp.QuoteMeta(library)+` v0\.(\d+)\.\d+$`).FindAllSubmatch(modfile, -1)
		if len(pinned) != 1 || string(pinned[0][1]) != production[1] {
			t.Errorf("production.mod must require %s at v0.%s.x, the minor release production runs (%s)",
				library, production[1], config.Spec.Cluster.KubernetesVersion)
		}
	}
}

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
// with one required node-affinity term that only excludes Windows nodes. Its
// first volume is the source pod's volume folder, an untyped host path.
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
				"uid": pvbUID, "controller": true,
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
			// The DefaultTolerationSeconds admission plugin adds these to every
			// pod before admission policies run.
			"tolerations": []any{
				map[string]any{"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(300)},
				map[string]any{"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(300)},
			},
			"containers": []any{map[string]any{
				"name":            pvbUID,
				"image":           "velero/velero:v1.18.4",
				"imagePullPolicy": "Never",
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "5m", "memory": "8Mi"},
					"limits":   map[string]any{"cpu": "500m", "memory": "1Gi"},
				},
				"volumeMounts": []any{map[string]any{
					"name": pvbUID, "mountPath": "/" + pvbUID, "mountPropagation": "HostToContainer",
				}},
			}},
			"volumes": []any{map[string]any{
				"name": pvbUID,
				"hostPath": map[string]any{
					"path": "/var/lib/kubelet/pods/22222222-2222-4222-8222-222222222222/volumes/kubernetes.io~csi/pvc-1/mount",
					// API defaulting sets an empty type: no check before mounting.
					"type": "",
				},
			}},
		},
	}}
}

func typedPod(t *testing.T, pod *unstructured.Unstructured) *corev1.Pod {
	t.Helper()
	var typed corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(pod.Object, &typed, true); err != nil {
		t.Fatal(err)
	}
	return &typed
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

// admit runs the policy the way the API server does: on a typed Pod, with one
// versioned object shared by the match conditions and the patch. The API
// server's own constructor builds that object, so the same code runs on every
// Kubernetes release the suite is built against.
func (r policyRunner) admit(t *testing.T, fixture *unstructured.Unstructured, creator string) (bool, *corev1.Pod) {
	t.Helper()
	pod := typedPod(t, fixture)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := admission.NewObjectInterfacesFromScheme(scheme)
	a := admission.NewAttributesRecord(pod, nil, podGVK, pod.Namespace, pod.Name, podGVR, "", admission.Create,
		&metav1.CreateOptions{}, false, &user.DefaultInfo{Name: creator})
	v, err := admission.NewVersionedAttributes(a, podGVK, objects)
	if err != nil {
		t.Fatal(err)
	}
	if _, typed := v.GetObject().(*corev1.Pod); !typed {
		t.Fatalf("admission must see a typed Pod, got %T", v.GetObject())
	}
	result := r.matcher.Match(context.Background(), v, nil, nil)
	if result.Error != nil {
		t.Fatalf("match error: %v", result.Error)
	}
	if !result.Matches {
		return false, nil
	}
	out, err := patch.NewJSONPatcher(r.mutation).Patch(r.compiler.CreateContext(context.Background()),
		patch.Request{MatchedResource: podGVR, VersionedAttributes: v, ObjectInterfaces: objects},
		celconfig.RuntimeCELCostBudget)
	if err != nil {
		t.Fatalf("patch error: %v", err)
	}
	patched, ok := out.(*corev1.Pod)
	if !ok {
		t.Fatalf("patched object has type %T, want *v1.Pod", out)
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

	noSchedule := map[string]any{"operator": "Exists", "effect": "NoSchedule"}
	defaultTolerations := append(transferPod().Object["spec"].(map[string]any)["tolerations"].([]any), noSchedule)
	for _, test := range []struct {
		name            string
		tolerations     []any
		wantTolerations []any
		hostPathType    string
	}{
		{"default tolerations kept", nil, defaultTolerations, ""},
		{"no tolerations", []any{}, []any{noSchedule}, ""},
		// A later Velero release may type the source folder itself.
		{"source already typed Directory", nil, defaultTolerations, "Directory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod := transferPod()
			if test.tolerations != nil {
				pod.Object["spec"].(map[string]any)["tolerations"] = test.tolerations
			}
			if test.hostPathType != "" {
				pod.Object["spec"].(map[string]any)["volumes"].([]any)[0].(map[string]any)["hostPath"].(map[string]any)["type"] = test.hostPathType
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
			spec["volumes"].([]any)[0].(map[string]any)["hostPath"].(map[string]any)["type"] = "Directory"
			if !apiequality.Semantic.DeepEqual(patched, typedPod(t, want)) {
				got, _ := yaml.Marshal(patched)
				t.Fatalf("unexpected patched pod:\n%s", got)
			}

			// Only the scheduler can place the pod, only on the source node, and
			// the kubelet mounts the source folder only while it exists.
			terms := patched.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			if patched.Spec.NodeName != "" || len(terms) != 1 || len(terms[0].MatchFields) != 1 ||
				!reflect.DeepEqual(terms[0].MatchFields[0], corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{sourceNode}}) ||
				patched.Spec.PriorityClassName != "" || patched.Spec.Containers[0].Resources.Requests.Memory().String() != "8Mi" ||
				patched.Spec.Volumes[0].HostPath.Type == nil || *patched.Spec.Volumes[0].HostPath.Type != corev1.HostPathDirectory {
				t.Fatalf("the pod must wait for the scheduler on %s, read an existing folder, and keep its priority and requests: %+v", sourceNode, patched.Spec)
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
	volume := func(p *unstructured.Unstructured) map[string]any {
		return spec(p)["volumes"].([]any)[0].(map[string]any)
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
		{"source volume not first", nodeAgentSA, func(p *unstructured.Unstructured) {
			spec(p)["volumes"] = append([]any{map[string]any{"name": "cache", "emptyDir": map[string]any{}}}, spec(p)["volumes"].([]any)...)
		}},
		{"first volume named for another backup", nodeAgentSA, func(p *unstructured.Unstructured) { volume(p)["name"] = "other" }},
		{"source volume not a host path", nodeAgentSA, func(p *unstructured.Unstructured) {
			delete(volume(p), "hostPath")
			volume(p)["emptyDir"] = map[string]any{}
		}},
		// Moving the pin would let a type that creates a missing folder back
		// up an empty one.
		{"host path typed to create a missing folder", nodeAgentSA, func(p *unstructured.Unstructured) {
			volume(p)["hostPath"].(map[string]any)["type"] = "DirectoryOrCreate"
		}},
		{"host path typed as another kind", nodeAgentSA, func(p *unstructured.Unstructured) {
			volume(p)["hostPath"].(map[string]any)["type"] = "File"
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
