package gatewayreceiver_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	registration "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/storage"
	"sigs.k8s.io/yaml"
)

func TestNativeGatewayRecoveryEviction(t *testing.T) {
	load := func(name string, target any) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "k8s", "providers", "hetzner", "infrastructure", "controllers", "gateway-controller-recovery", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(raw, target); err != nil {
			t.Fatal(err)
		}
	}
	var policy registration.ValidatingAdmissionPolicy
	var binding registration.ValidatingAdmissionPolicyBinding
	load("validating-admission-policy.yaml", &policy)
	load("validating-admission-policy-binding.yaml", &binding)
	if binding.Spec.PolicyName != policy.Name || !reflect.DeepEqual(binding.Spec.ValidationActions, []registration.ValidationAction{registration.Warn, registration.Audit}) {
		t.Fatal("the initial binding must report validation results without denying evictions")
	}
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != registration.Fail || len(policy.Spec.MatchConditions) != 1 || len(policy.Spec.Validations) != 1 {
		t.Fatal("the policy must match the recovery identity and evaluate one fail-closed validation")
	}
	match := policy.Spec.MatchConstraints
	scope := registration.NamespacedScope
	wantRule := registration.NamedRuleWithOperations{RuleWithOperations: registration.RuleWithOperations{
		Operations: []registration.OperationType{registration.Create},
		Rule:       registration.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods/eviction"}, Scope: &scope},
	}}
	if match == nil || !reflect.DeepEqual(match.ResourceRules, []registration.NamedRuleWithOperations{wantRule}) {
		t.Fatal("the policy must select namespaced Pod eviction requests only")
	}

	c := compiler(t, policy.Spec.Variables)
	mode := environment.StoredExpressions
	options := plugincel.OptionalVariableDeclarations{}
	condition := policy.Spec.MatchConditions[0]
	conditionProgram := c.CompileCondition([]plugincel.ExpressionAccessor{&matchconditions.MatchCondition{Name: condition.Name, Expression: condition.Expression}}, options, mode)
	validationProgram := c.CompileCondition([]plugincel.ExpressionAccessor{&validating.ValidationCondition{Expression: policy.Spec.Validations[0].Expression}}, options, mode)
	if len(conditionProgram.CompilationErrors()) != 0 || len(validationProgram.CompilationErrors()) != 0 {
		t.Fatalf("native compilation failed: %v %v", conditionProgram.CompilationErrors(), validationProgram.CompilationErrors())
	}
	matcher := matchconditions.NewMatcher(conditionProgram, policy.Spec.FailurePolicy, "policy", "validate", policy.Name)
	const account = "system:serviceaccount:kube-system:gateway-controller-recovery"
	const name = "cilium-operator-6dd8d8c6f7-vqwmz"
	uid := types.UID("3abc1a52-76c0-4807-b43a-8fb0fae782a1")
	deleteByUID := &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	kind := schema.GroupVersionKind{Group: "policy", Version: "v1", Kind: "Eviction"}
	resource := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	for _, tc := range []struct {
		name, target, namespace, user string
		options                       *metav1.DeleteOptions
		matches, passes               bool
	}{
		{"operator with UID", name, "kube-system", account, deleteByUID, true, true},
		{"unrelated pod", "other-controller-6dd8d8c6f7-vqwmz", "kube-system", account, deleteByUID, true, false},
		{"missing UID", name, "kube-system", account, nil, true, false},
		{"other namespace", name, "example", account, deleteByUID, true, false},
		{"other identity", "other-controller-6dd8d8c6f7-vqwmz", "kube-system", "system:serviceaccount:kube-system:other", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &policyv1.Eviction{
				TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
				ObjectMeta: metav1.ObjectMeta{Name: tc.target, Namespace: tc.namespace}, DeleteOptions: tc.options,
			}
			attrs := admission.NewAttributesRecord(obj, nil, kind, tc.namespace, tc.target, resource, "eviction", admission.Create, &metav1.CreateOptions{}, false, &user.DefaultInfo{Name: tc.user})
			versioned := &admission.VersionedAttributes{Attributes: attrs, VersionedKind: kind, VersionedObject: admission.NewLazyObject(obj)}
			ctx := c.CreateContext(context.Background())
			matched := matcher.Match(ctx, versioned, nil, nil)
			if matched.Error != nil || matched.Matches != tc.matches {
				t.Fatalf("match = %+v, want %v", matched, tc.matches)
			}
			if !tc.matches {
				return
			}
			request := plugincel.CreateAdmissionRequest(attrs, metav1.GroupVersionResource(resource), metav1.GroupVersionKind(kind))
			result, _, err := validationProgram.ForInput(ctx, versioned, (*admissionv1.AdmissionRequest)(request), plugincel.OptionalVariableBindings{}, nil, celconfig.RuntimeCELCostBudget)
			if err != nil || len(result) != 1 || result[0].Error != nil || result[0].EvalResult.Value() != tc.passes {
				t.Fatalf("validation = %v, %v, want %v", result, err, tc.passes)
			}
		})
	}

	t.Run("storage precondition rejects a same-name replacement", func(t *testing.T) {
		// The Eviction sent after discovery keeps its UID even if the Pod changes.
		// CEL sees the same request above. Storage compares that UID with the Pod it holds.
		preconditions := storage.Preconditions{UID: deleteByUID.Preconditions.UID}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system", UID: uid}}
		key := "/pods/" + pod.Namespace + "/" + pod.Name
		if err := preconditions.Check(key, pod); err != nil {
			t.Fatalf("storage precondition rejected the observed Pod: %v", err)
		}

		replacement := pod.DeepCopy()
		replacement.UID = "f8ddfe9f-6bed-4a2d-bc62-2cb3bc8ab477"
		if err := preconditions.Check(key, replacement); !storage.IsInvalidObj(err) {
			t.Fatalf("storage precondition for the replacement returned %v, want invalid object", err)
		}
	})
}
