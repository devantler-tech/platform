// Package kturbineplace pins the closed-off place of KTurbine (platform#8773): what the engine may do in the
// cluster, and that a check Pod, which runs code a model has written, has no way out.
package kturbineplace

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const k8s = "../../../k8s/"

type object = map[string]any

var ours = []string{"kturbine", "kturbine-checks"}

// refresher is what keeps the engine's GitHub token fresh. scripts/tests/github-token-refresher pins all of it.
var refresher = []string{
	"CiliumNetworkPolicy/kturbine/allow-github-token-refresher", "ConfigMap/kturbine/github-token-refresher",
	"Deployment/kturbine/github-token-refresher", "ServiceAccount/kturbine/github-token-refresher",
}

// at walks through maps and returns nil where the way ends.
func at(v any, path ...string) any {
	for _, key := range path {
		next, ok := v.(object)
		if !ok {
			return nil
		}
		v = next[key]
	}
	return v
}

func text(v any, path ...string) string {
	s, _ := at(v, path...).(string)
	return s
}

func list(v any, path ...string) []any {
	l, _ := at(v, path...).([]any)
	return l
}

func name(doc object) string {
	parts := []string{text(doc, "kind"), text(doc, "metadata", "namespace"), text(doc, "metadata", "name")}
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "/")
}

// build renders one directory as Flux does.
func build(t *testing.T, dir string) []object {
	t.Helper()
	out, err := exec.Command("kubectl", "kustomize", dir).Output()
	if err != nil {
		t.Fatal("kubectl kustomize", dir, err)
	}
	var docs []object
	for raw := range strings.SplitSeq(string(out), "\n---\n") {
		var doc object
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(dir, err)
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs
}

// production is every object that Flux applies.
func production(t *testing.T) []object {
	t.Helper()
	var docs []object
	layers := 0
	for _, doc := range build(t, k8s+"clusters/prod") {
		if doc["kind"] == "Kustomization" {
			layers++
			docs = append(docs, build(t, k8s+text(doc, "spec", "path"))...)
		}
	}
	if layers < 8 {
		t.Fatal("did not read the layers", layers)
	}
	return docs
}

func reviewed(t *testing.T) map[string]object {
	t.Helper()
	raw, err := os.ReadFile("reviewed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]object
	if err := yaml.UnmarshalStrict(raw, &want); err != nil {
		t.Fatal(err)
	}
	return want
}

// problems says what in the cluster gives KTurbine or its checks more than was reviewed.
func problems(docs []object, want map[string]object) []string {
	var found []string
	say := func(format string, args ...any) { found = append(found, fmt.Sprintf(format, args...)) }
	seen := map[string]int{}
	for _, doc := range docs {
		key, kind := name(doc), text(doc, "kind")
		if slices.Contains(refresher, key) {
			continue
		}
		if slices.Contains(ours, text(doc, "metadata", "namespace")) || kind == "Namespace" && slices.Contains(ours, text(doc, "metadata", "name")) {
			seen[key]++
			got := object{}
			for field, value := range doc {
				if !slices.Contains([]string{"apiVersion", "kind", "metadata"}, field) {
					got[field] = value
				}
			}
			// Without a value, only its name is reviewed here.
			if reviewed, ok := want[key]; !ok || reviewed != nil && !reflect.DeepEqual(got, reviewed) {
				say("%s is not the reviewed one", key)
			}
			if kind == "Namespace" {
				for label, value := range map[string]string{
					"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
				} {
					if text(doc, "metadata", "labels", label) != value {
						say("%s has no %s: %s", key, label, value)
					}
				}
			}
			continue
		}
		switch kind {
		case "RoleBinding", "ClusterRoleBinding":
			for _, subject := range list(doc, "subjects") {
				who := text(subject, "namespace") + " " + text(subject, "name")
				if slices.ContainsFunc(ours, func(ns string) bool {
					return text(subject, "namespace") == ns || strings.HasSuffix(who, ":"+ns) || strings.Contains(who, ":"+ns+":")
				}) {
					say("%s gives rights to %s", key, who)
				}
			}
		case "CiliumClusterwideNetworkPolicy":
			// Rules add up, so one that allows something has to name a namespace of its own.
			for _, spec := range append(list(doc, "specs"), at(doc, "spec")) {
				if len(list(spec, "egress")) == 0 && len(list(spec, "ingress")) == 0 {
					continue
				}
				where := text(spec, "endpointSelector", "matchLabels", "k8s:io.kubernetes.pod.namespace")
				if where == "" || slices.Contains(ours, where) {
					say("%s opens a way for every Pod", key)
				}
			}
		}
	}
	for key := range want {
		if seen[key] != 1 {
			say("%s is there %d times", key, seen[key])
		}
	}
	return found
}

func clone(t *testing.T, docs []object) []object {
	t.Helper()
	raw, err := json.Marshal(docs)
	var out []object
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func parse(t *testing.T, raw string) object {
	t.Helper()
	var doc object
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestThePlaceIsClosed(t *testing.T) {
	docs, want := production(t), reviewed(t)
	if found := problems(docs, want); len(found) != 0 {
		t.Fatal(strings.Join(found, "\n"))
	}

	pick := func(docs []object, key string) object {
		i := slices.IndexFunc(docs, func(doc object) bool { return name(doc) == key })
		if i < 0 {
			t.Fatal("no", key)
		}
		return docs[i]
	}
	const role, check = "Role/kturbine-checks/kturbine-checks", "CiliumNetworkPolicy/kturbine-checks/allow-check"
	add := func(raw string) func([]object) []object {
		return func(docs []object) []object { return append(docs, parse(t, raw)) }
	}
	for what, change := range map[string]func([]object) []object{
		"the engine may read Secrets": func(docs []object) []object {
			doc := pick(docs, role)
			doc["rules"] = append(list(doc, "rules"), parse(t, `{apiGroups: [""], resources: [secrets], verbs: [get]}`))
			return docs
		},
		"the engine may run commands in a Pod": func(docs []object) []object {
			rule := list(pick(docs, role), "rules")[1].(object)
			rule["resources"] = append(list(rule, "resources"), "pods/exec")
			return docs
		},
		"the engine gets a role elsewhere": add(`{kind: RoleBinding, metadata: {namespace: kagent, name: more},
			subjects: [{kind: ServiceAccount, name: kturbine, namespace: kturbine}]}`),
		"the engine gets a role as a user": add(`{kind: ClusterRoleBinding, metadata: {name: more},
			subjects: [{kind: User, name: "system:serviceaccount:kturbine:kturbine"}]}`),
		"its whole namespace gets a role": add(`{kind: ClusterRoleBinding, metadata: {name: more},
			subjects: [{kind: Group, name: "system:serviceaccounts:kturbine"}]}`),
		"a check may ask for names": func(docs []object) []object {
			doc := pick(docs, check)
			at(doc, "spec").(object)["egressDeny"] = list(doc, "spec", "egressDeny")[1:]
			return docs
		},
		"a check may reach the internet": func(docs []object) []object {
			doc := pick(docs, check)
			at(doc, "spec").(object)["egress"] = append(list(doc, "spec", "egress"), parse(t, `{toEntities: [world]}`))
			return docs
		},
		"a second rule opens the checks": add(`{kind: CiliumNetworkPolicy, metadata: {namespace: kturbine-checks, name: more},
			spec: {endpointSelector: {}, egress: [{toEntities: [cluster]}]}}`),
		"a rule for the whole cluster opens the checks": add(`{kind: CiliumClusterwideNetworkPolicy, metadata: {name: more},
			spec: {endpointSelector: {}, egress: [{toEntities: [cluster]}]}}`),
		"a check may run with more rights": func(docs []object) []object {
			at(pick(docs, "Namespace/kturbine-checks"), "metadata", "labels").(object)["pod-security.kubernetes.io/enforce"] = "privileged"
			return docs
		},
		"something runs there": add(`{kind: Deployment, metadata: {namespace: kturbine, name: more}}`),
		"a rule is gone": func(docs []object) []object {
			return slices.DeleteFunc(docs, func(doc object) bool { return name(doc) == check })
		},
	} {
		if len(problems(change(clone(t, docs)), want)) == 0 {
			t.Errorf("not noticed: %s", what)
		}
	}
}

// The engine holds a task that another model or level answered. So its settings have to name what each Agent really
// runs with.
func TestTheSettingsNameTheAgentsModelAndLevel(t *testing.T) {
	objects := map[string]object{}
	for _, doc := range production(t) {
		objects[name(doc)] = doc
	}
	get := func(kind, name string) object {
		doc, ok := objects[kind+"/agentic-engineer/"+name]
		if !ok {
			t.Fatal("no", kind, name)
		}
		return doc
	}
	type options []struct {
		Steps []struct{ Lane, Model, Effort string }
	}
	var settings struct {
		Workflows map[string]struct{ Options options }
		Repeat    struct {
			Listen, URL string
			Options     map[string]options
		}
		Lanes map[string]struct {
			Agent, SubAgents string
			Paid             any
			Closed           bool
		}
	}
	raw := text(objects["ConfigMap/kturbine/kturbine-settings"], "data", "settings.json")
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		t.Fatal(err)
	}
	if len(settings.Lanes) == 0 || len(settings.Workflows) == 0 || len(settings.Repeat.Options) == 0 {
		t.Fatal("no lanes, no workflows or no repeated tasks")
	}
	for lane, l := range settings.Lanes {
		agent, ok := strings.CutPrefix(l.Agent, "agentic-engineer/kturbine-")
		if !ok || l.SubAgents != "off" || l.Paid != nil {
			t.Errorf("%s does not run on an Agent of KTurbine's own, alone and without a price per call", lane)
			continue
		}
		// The answer to a repeated task is on GitHub. A closed lane is one whose Agent has no way there.
		want := []string{"claude-sign-in", "lane-switch", "public-code"}
		if l.Closed {
			want[2] = "kturbine-code"
		}
		var ways []string
		for _, ref := range list(get("Agent", "kturbine-"+agent), "spec", "egressPolicyRefs") {
			ways = append(ways, text(ref, "name"))
		}
		if !slices.Equal(ways, want) {
			t.Errorf("%s reaches %v, not %v", lane, ways, want)
		}
	}
	code := list(get("EgressPolicy", "kturbine-code"), "spec", "destinations")
	if at := settings.Repeat; len(code) != 1 || text(code[0], "origin") != at.URL || !strings.HasSuffix(at.URL, at.Listen) {
		t.Errorf("the engine hands out the code at %s, but the closed Agents reach %v", at.URL, code)
	}
	all := map[string]options{}
	for kind, workflow := range settings.Workflows {
		all[kind] = workflow.Options
	}
	for kind, repeated := range settings.Repeat.Options {
		all["repeated "+kind] = repeated
		for _, option := range repeated {
			for _, step := range option.Steps {
				if !settings.Lanes[step.Lane].Closed {
					t.Errorf("%s is repeated on %s, whose Agent can look the answer up", kind, step.Lane)
				}
			}
		}
	}
	for kind, some := range all {
		for _, option := range some {
			for _, step := range option.Steps {
				key := settings.Lanes[step.Lane].Agent
				spec := at(get("Agent", strings.TrimPrefix(key, "agentic-engineer/")), "spec")
				model := text(get("AgentTemplate", text(spec, "template", "ref", "name")), "spec", "modelConfig", "name")
				if got := text(get("ModelConfig", model), "spec", "model"); got != step.Model {
					t.Errorf("%s: %s runs %s, not %s", kind, key, got, step.Model)
				}
				efforts := map[string]string{}
				for _, env := range list(get("Harness", text(spec, "harnessRef", "name")), "spec", "env") {
					if text(env, "name") == "LANE_MODEL_EFFORTS" {
						if err := json.Unmarshal([]byte(text(env, "value")), &efforts); err != nil {
							t.Fatal(err)
						}
					}
				}
				if efforts[key] != step.Effort {
					t.Errorf("%s: %s runs at %q, not at %q", kind, key, efforts[key], step.Effort)
				}
			}
		}
	}
}

// The scanner cannot see that the engine's token is short-lived, so .trivyignore.yaml excepts its Jobs.
func TestTheEnginesTokenIsShortLived(t *testing.T) {
	jobs := 0
	for _, doc := range production(t) {
		if at(doc, "kind") != "Job" || at(doc, "metadata", "namespace") != "kturbine" {
			continue
		}
		jobs++
		pod := at(doc, "spec", "template", "spec")
		if at(pod, "automountServiceAccountToken") != false {
			t.Errorf("%s mounts a token by itself", name(doc))
		}
		tokens := 0
		for _, volume := range list(pod, "volumes") {
			for _, source := range list(volume, "projected", "sources") {
				if token := at(source, "serviceAccountToken"); token != nil {
					tokens++
					if life, ok := at(token, "expirationSeconds").(float64); !ok || life > 3600 {
						t.Errorf("%s: a token lives longer than an hour", name(doc))
					}
				}
			}
		}
		if tokens != 1 {
			t.Errorf("%s has %d tokens, want one", name(doc), tokens)
		}
	}
	if jobs == 0 {
		t.Error("there is no Job of the engine")
	}
}
