package preparation_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const driftCheck = "private-mail-drift-check"
const bookkeeperEnrollmentArg = "--bookkeeper-sandbox-enrollment-dir=/var/lib/stalwart/bookkeeper-sandbox-enrollment"

func TestMailAlertJournalPreflightAllowsVolumeProvisioning(t *testing.T) {
	objects := render(t, "k8s/providers/hetzner/infrastructure/controllers")
	spec := mapping(t, object(t, objects, "Job", "mail-alert-journal-preflight")["spec"])
	if spec["activeDeadlineSeconds"] != nil {
		t.Error("the journal preflight must remain eligible to run while its volume is provisioning")
	}
	if spec["backoffLimit"] != 3 {
		t.Errorf("the journal preflight must retry failed probes with backoffLimit 3, got %v", spec["backoffLimit"])
	}
}

// mailContainer returns one container of the rendered production mail server.
func mailContainer(t *testing.T, objects []map[string]any, group, name string) map[string]any {
	t.Helper()
	pod := mapping(t, mapping(t, mapping(t, object(t, objects, "StatefulSet", "private-mail")["spec"])["template"])["spec"])
	for _, item := range sequence(t, pod[group]) {
		if container := mapping(t, item); container["name"] == name {
			return container
		}
	}
	t.Fatalf("missing mail container %s", name)
	return nil
}

// driftCheckPod returns the rendered check's pod and its only container.
func driftCheckPod(t *testing.T, objects []map[string]any) (pod, check map[string]any) {
	t.Helper()
	job := mapping(t, mapping(t, mapping(t, object(t, objects, "CronJob", driftCheck)["spec"])["jobTemplate"])["spec"])
	pod = mapping(t, mapping(t, job["template"])["spec"])
	containers := sequence(t, pod["containers"])
	if len(containers) != 1 || pod["initContainers"] != nil {
		t.Fatal("the check runs as one container, with no other process next to its inputs")
	}
	return pod, mapping(t, containers[0])
}

// A check that runs twice at once, is retried until it passes, never ends, or is
// not due can hide a drift or a check that could not run.
func TestDriftCheckRunsHourlyAndShowsEveryFailure(t *testing.T) {
	cron := object(t, render(t, productionInfrastructure), "CronJob", driftCheck)
	if mapping(t, cron["metadata"])["namespace"] != "private-mail" {
		t.Fatal("the check must run beside its inputs")
	}
	spec := mapping(t, cron["spec"])
	minute := regexp.MustCompile(`^([0-9]{1,2}) \* \* \* \*$`).FindStringSubmatch(stringField(t, spec, "schedule"))
	if minute == nil {
		t.Fatalf("the check must run every hour, got %v", spec["schedule"])
	}
	if at, err := strconv.Atoi(minute[1]); err != nil || at%5 == 0 || at > 59 {
		t.Fatalf("the check must not start on a round minute, when the cluster's other jobs do, got %s", minute[1])
	}
	for field, want := range map[string]any{
		"concurrencyPolicy": "Forbid", "startingDeadlineSeconds": 300,
		"successfulJobsHistoryLimit": 1, "failedJobsHistoryLimit": 1,
		"suspend": nil,
	} {
		if spec[field] != want {
			t.Fatalf("%s = %v, want %v", field, spec[field], want)
		}
	}
	job := mapping(t, mapping(t, spec["jobTemplate"])["spec"])
	if job["backoffLimit"] != 0 || job["activeDeadlineSeconds"] != 600 {
		t.Fatalf("a run must fail once and end, got backoffLimit %v and deadline %v", job["backoffLimit"], job["activeDeadlineSeconds"])
	}
	template := mapping(t, job["template"])
	if !reflect.DeepEqual(mapping(t, template["metadata"])["labels"], map[string]any{"app": driftCheck}) {
		t.Fatal("the pod's label is what the network policy admits")
	}
	if mapping(t, template["spec"])["restartPolicy"] != "Never" {
		t.Fatal("a failed check must not be restarted until it passes")
	}
}

// The check pod has no host or Kubernetes API authority.
func TestDriftCheckPodIsRestricted(t *testing.T) {
	pod, check := driftCheckPod(t, render(t, productionInfrastructure))
	if pod["automountServiceAccountToken"] != false || pod["serviceAccountName"] != nil || pod["hostNetwork"] != nil || pod["hostPID"] != nil || pod["hostIPC"] != nil {
		t.Fatal("the check must not gain host or Kubernetes API authority")
	}
	if !reflect.DeepEqual(pod["securityContext"], map[string]any{
		"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
		"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": map[string]any{"type": "RuntimeDefault"},
	}) {
		t.Fatalf("unexpected pod security context: %v", pod["securityContext"])
	}
	if !reflect.DeepEqual(check["securityContext"], map[string]any{
		"runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
		"capabilities": map[string]any{"drop": []any{"ALL"}}, "seccompProfile": map[string]any{"type": "RuntimeDefault"},
		"seLinuxOptions": map[string]any{},
	}) {
		t.Fatalf("unexpected container security context: %v", check["securityContext"])
	}
	resources := mapping(t, check["resources"])
	for _, kind := range []string{"requests", "limits"} {
		values := mapping(t, resources[kind])
		if values["cpu"] == nil || values["memory"] == nil || len(values) != 2 {
			t.Fatalf("the check must bound its CPU and memory, got %s %v", kind, values)
		}
	}
}

// The check uses the same account declaration as setup. Credential enrollment
// runs only during setup.
func TestDriftCheckDeclaresWhatTheSetupDeclares(t *testing.T) {
	objects := render(t, productionInfrastructure)
	pod, check := driftCheckPod(t, objects)
	setup := mailContainer(t, objects, "initContainers", "configure")
	setupArgs := sequence(t, setup["args"])
	checkArgs := sequence(t, check["args"])
	if slices.Contains(checkArgs, any(bookkeeperEnrollmentArg)) || !slices.Equal(setupArgs, append(slices.Clone(checkArgs), bookkeeperEnrollmentArg)) {
		t.Fatalf("the check must run with the shared flags and enrollment must run only at setup\n check: %v\n setup: %v", checkArgs, setupArgs)
	}
	// Execute the initializer's wrapper against synthetic inputs and a recorder
	// so it can only add the two bootstrap-only flags under the intended condition.
	work := t.TempDir()
	record := filepath.Join(work, "record")
	if err := os.WriteFile(record, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(work, ".portal-booking-enrollment")
	cmd := sequence(t, setup["command"])
	if len(cmd) != 5 || cmd[0] != "/usr/bin/sh" || cmd[1] != "-eu" || cmd[2] != "-c" ||
		cmd[4] != "configure-private-mail" {
		t.Fatalf("the setup must run the booking enrollment wrapper: %v", cmd)
	}
	wrapper := strings.NewReplacer("/usr/local/bin/private-mail-bootstrap", record,
		"/etc/private-mail/", work+"/", "/var/lib/stalwart/.portal-booking-enrollment", stage).Replace(cmd[3].(string))
	want := "bootstrap\n"
	args := []string{"-eu", "-c", wrapper, "configure-private-mail"}
	for _, value := range sequence(t, setup["args"]) {
		arg := value.(string)
		want += arg + "\n"
		args = append(args, arg)
	}
	// Missing inputs and a partial declaration must leave the shared flags alone.
	run := func(expected string) {
		t.Helper()
		if output, err := exec.Command("/bin/sh", args...).CombinedOutput(); err != nil || string(output) != expected {
			t.Fatalf("the wrapper ran with %q, want %q (%v)", output, expected, err)
		}
	}
	run(want)
	if err := os.WriteFile(filepath.Join(work, "portal-booking-source-calendar"), []byte("calendar"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(want)
	if err := os.WriteFile(filepath.Join(work, "portal-booking-proof-start"), []byte("2026-01-02T15:04:05Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(want + "--portal-booking-availability\n--portal-booking-enrollment-dir=" + stage + "\n")
	if staging, err := os.Lstat(stage); err != nil || !staging.IsDir() || staging.Mode().Perm() != 0o700 {
		t.Fatal("the initializer must stage credentials in an owner-only directory")
	}
	// The server is found through its Service's environment variable: no DNS.
	service := object(t, objects, "Service", "private-mail-management")
	if mapping(t, service["metadata"])["namespace"] != "private-mail" || !reflect.DeepEqual(service["spec"], map[string]any{
		"type": "ClusterIP", "selector": map[string]any{"app": "private-mail"},
		"ports": []any{map[string]any{"name": "management", "port": 8080, "targetPort": "drift-proxy"}},
	}) {
		t.Fatalf("the management Service must lead to the private drift proxy: %v", service["spec"])
	}
	if !reflect.DeepEqual(check["command"], []any{
		"/usr/local/bin/private-mail-bootstrap", "check", "--url=http://$(PRIVATE_MAIL_MANAGEMENT_SERVICE_HOST):8080", "--api-key",
	}) || pod["enableServiceLinks"] != true {
		t.Fatalf("the check must run the read-only subcommand against the management Service, got %v", check["command"])
	}
	for _, port := range sequence(t, mailContainer(t, objects, "containers", "client-proxy")["ports"]) {
		if named := mapping(t, port); named["name"] == "drift-proxy" && named["containerPort"] == 8082 {
			return
		}
	}
	t.Fatal("the drift proxy must listen on the port the network policy admits")
}

// Another image would compare the server with another version's plan.
func TestDriftCheckRunsTheServersImage(t *testing.T) {
	objects := render(t, productionInfrastructure)
	_, check := driftCheckPod(t, objects)
	image := stringField(t, check, "image")
	if !regexp.MustCompile(`^ghcr\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[a-f0-9]{64}$`).MatchString(image) {
		t.Fatalf("the check's image is not pinned by digest: %s", image)
	}
	for group, name := range map[string]string{"initContainers": "configure", "containers": "private-mail"} {
		if other := mailContainer(t, objects, group, name)["image"]; other != image {
			t.Fatalf("the check runs %s and %s runs %v", image, name, other)
		}
	}
}

// The check gets its own credential and shares only the inputs it compares.
func TestDriftCheckHoldsOnlyItsFourInputs(t *testing.T) {
	objects := render(t, productionInfrastructure)
	pod, check := driftCheckPod(t, objects)
	input := func(secret, key, path string) any {
		return map[string]any{"secret": map[string]any{"name": secret, "items": []any{map[string]any{"key": key, "path": path}}}}
	}
	if !reflect.DeepEqual(pod["volumes"], []any{map[string]any{"name": "check-inputs", "projected": map[string]any{
		"defaultMode": 0o440,
		"sources": []any{
			input("private-mail-settings", "settings.json", "settings.json"),
			input("private-mail-drift-key", "api-key", "drift-api-key"),
			input("private-mail-relay", "username", "relay-username"),
			input("private-mail-aliases", "aliases", "maintainer-aliases"),
		},
	}}}) {
		t.Fatalf("the check must hold exactly its four inputs, got %v", pod["volumes"])
	}
	if !reflect.DeepEqual(check["volumeMounts"], []any{map[string]any{"name": "check-inputs", "mountPath": "/etc/private-mail", "readOnly": true}}) {
		t.Fatalf("the check must mount its inputs alone, read-only, got %v", check["volumeMounts"])
	}
	if check["env"] != nil || check["envFrom"] != nil {
		t.Fatal("the check takes no input from its environment")
	}

	// Both commands read the same Secret entries for the inputs they compare.
	setup := map[string]string{}
	var proofName string
	server := mapping(t, mapping(t, mapping(t, object(t, objects, "StatefulSet", "private-mail")["spec"])["template"])["spec"])
	for _, item := range sequence(t, server["volumes"]) {
		volume := mapping(t, item)
		if volume["name"] != "private-inputs" {
			continue
		}
		for _, source := range sequence(t, mapping(t, volume["projected"])["sources"]) {
			projection := mapping(t, source)
			if configMap := projection["configMap"]; configMap != nil {
				proof := mapping(t, configMap)
				proofName = stringField(t, proof, "name")
				items := []any{map[string]any{"key": "portal-booking-proof-start", "path": "portal-booking-proof-start"}}
				if !strings.HasPrefix(proofName, "private-mail-portal-booking-proof-") || !reflect.DeepEqual(proof["items"], items) {
					t.Fatal("setup must project only the fixed working-hours proof from its generated ConfigMap")
				}
				continue
			}
			secret := mapping(t, projection["secret"])
			for _, value := range sequence(t, secret["items"]) {
				entry := mapping(t, value)
				setup[stringField(t, entry, "path")] = stringField(t, secret, "name") + "/" + stringField(t, entry, "key")
			}
		}
	}
	if proofName == "" {
		t.Fatal("setup did not project the working-hours proof")
	}
	proof := object(t, objects, "ConfigMap", proofName)
	if mapping(t, proof["metadata"])["namespace"] != "private-mail" ||
		!reflect.DeepEqual(proof["data"], map[string]any{"portal-booking-proof-start": "2026-01-19T02:00:00Z"}) ||
		setup["portal-booking-proof-start"] != "" {
		t.Fatal("the proof must come from the dedicated mail ConfigMap")
	}
	for path, want := range map[string]string{
		"settings.json":  "private-mail-settings/settings.json",
		"relay-username": "private-mail-relay/username", "maintainer-aliases": "private-mail-aliases/aliases",
		"portal-booking-source-calendar": "private-mail-portal-booking-selection/portal-booking-source-calendar",
	} {
		if setup[path] != want {
			t.Fatalf("the setup reads %s from %q and the check from %q", path, setup[path], want)
		}
	}
	for path, source := range setup {
		if path == "drift-api-key" || strings.HasPrefix(source, "private-mail-drift-key/") {
			t.Fatal("the server setup must not mount the drift check's key")
		}
	}
}

func TestDriftCheckKeyUsesOneNamespacedStore(t *testing.T) {
	objects := render(t, productionInfrastructure)
	secret := object(t, objects, "ExternalSecret", "private-mail-drift-key")
	identity := object(t, objects, "ServiceAccount", driftCheck)
	store := object(t, objects, "SecretStore", driftCheck)
	for _, resource := range []map[string]any{secret, identity, store} {
		if mapping(t, resource["metadata"])["namespace"] != "private-mail" {
			t.Fatal("the drift check's key reader must stay in the mail namespace")
		}
	}
	spec := mapping(t, secret["spec"])
	if !reflect.DeepEqual(spec["secretStoreRef"], map[string]any{"kind": "SecretStore", "name": driftCheck}) ||
		!reflect.DeepEqual(spec["target"], map[string]any{"name": "private-mail-drift-key", "creationPolicy": "Owner"}) ||
		!reflect.DeepEqual(spec["data"], []any{map[string]any{"secretKey": "api-key", "remoteRef": map[string]any{
			"key": "infrastructure/email/drift-check", "property": "api-key",
		}}, map[string]any{"secretKey": "settings-key", "remoteRef": map[string]any{
			"key": "infrastructure/email/drift-check", "property": "settings-key",
		}}}) {
		t.Fatal("the drift check and the settings provider must use their own exact key record")
	}
	vault := mapping(t, mapping(t, mapping(t, store["spec"])["provider"])["vault"])
	auth := mapping(t, mapping(t, vault["auth"])["kubernetes"])
	if !reflect.DeepEqual(auth, map[string]any{
		"mountPath": "kubernetes", "role": "email-drift-check", "serviceAccountRef": map[string]any{"name": driftCheck},
	}) || identity["automountServiceAccountToken"] != false {
		t.Fatal("only External Secrets should request a token for the drift check's key reader")
	}
}

func TestBookkeeperSandboxMailboxPublisherCanReachOpenBao(t *testing.T) {
	const publisher = "bookkeeper-sandbox-mail-seed"
	controllers := render(t, "k8s/providers/hetzner/infrastructure/controllers")
	policy := object(t, controllers, "CiliumNetworkPolicy", "allow-"+publisher)
	want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{
			"app.kubernetes.io/name":     "openbao",
			"app.kubernetes.io/instance": "openbao",
		}},
		"ingress": []any{map[string]any{
			"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{
				"k8s:io.kubernetes.pod.namespace":         "private-mail",
				"k8s:io.cilium.k8s.policy.serviceaccount": publisher,
				"app.kubernetes.io/name":                  publisher,
			}}},
			"toPorts": []any{map[string]any{
				"ports": []any{map[string]any{"port": "8200", "protocol": "TCP"}},
			}},
		}},
	}
	if mapping(t, policy["metadata"])["namespace"] != "openbao" || !reflect.DeepEqual(policy["spec"], want) {
		t.Fatal("OpenBao ingress must allow only its API port from the sandbox mailbox publisher identity")
	}
}

// Only the check's pods and the settings provider's pods may reach the private
// proxy, and the check's pods may reach nothing else. The expected rules are whole, so that an added peer, port or rule, or a
// dropped deny, is a failure.
func TestDriftCheckNetworkIsExactInBothDirections(t *testing.T) {
	const oidcEgress = "private-mail-oidc-egress"
	const rotationIsolation = "agent-mail-rotation-isolated"
	const mailboxPublisher = "bookkeeper-sandbox-mail-seed"
	const mailboxPublisherPolicy = "allow-" + mailboxPublisher
	const mailReplies = "mail-replies"
	objects := render(t, productionInfrastructure)
	policies := map[string]map[string]any{}
	for _, item := range objects {
		metadata, _ := item["metadata"].(map[string]any)
		if metadata["namespace"] == "private-mail" && strings.Contains(fmt.Sprint(item["kind"]), "NetworkPolicy") {
			policies[stringField(t, metadata, "name")] = mapping(t, item["spec"])
		}
	}
	if len(policies) != 7 || policies["private-mail"] == nil || policies[driftCheck] == nil ||
		policies[oidcEgress] == nil || policies["private-mail-dex-relay"] == nil || policies[rotationIsolation] == nil || policies[mailboxPublisherPolicy] == nil || policies[mailReplies] == nil {
		t.Fatalf("the mail namespace needs the server, drift check, Dex egress, Dex relay, rotation isolation, sandbox publisher and mail replies policies, got %d", len(policies))
	}
	if want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"platform.devantler.tech/agent-mail-rotation-job": "true"}},
		"ingressDeny":      []any{map[string]any{"fromEntities": []any{"all"}}},
		"egressDeny":       []any{map[string]any{"toEntities": []any{"all"}}},
	}; !reflect.DeepEqual(policies[rotationIsolation], want) {
		t.Fatal("only the temporary credential rotation workers must be isolated from the network")
	}

	tcp := func(ports ...string) any {
		var list []any
		for _, port := range ports {
			list = append(list, map[string]any{"port": port, "protocol": "TCP"})
		}
		return []any{map[string]any{"ports": list}}
	}
	pods := func(app string) any {
		return []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "private-mail", "app": app}}}
	}
	notIn := func(key string, values ...string) any {
		var list []any
		for _, value := range values {
			list = append(list, value)
		}
		return []any{map[string]any{"key": key, "operator": "NotIn", "values": list}}
	}
	notPods := []any{"world", "host", "remote-node", "kube-apiserver", "ingress", "health", "init", "unmanaged"}
	otherNamespaces := map[string]any{"matchExpressions": notIn("k8s:io.kubernetes.pod.namespace", "private-mail")}
	// The program that answers mail holds a mailbox sign-in and reads what strangers wrote.
	names := []any{map[string]any{"matchName": "stalwart.${domain}"}}
	if want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"app": mailReplies}},
		// One empty rule names no peer, so nothing gets in.
		"ingress": []any{map[string]any{}},
		"egress": []any{
			map[string]any{"toFQDNs": names, "toPorts": tcp("443")},
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": "kagent", "app.kubernetes.io/component": "controller",
				}}},
				"toPorts": []any{map[string]any{
					"ports": []any{map[string]any{"port": "8083", "protocol": "TCP"}},
					"rules": map[string]any{"http": []any{map[string]any{"method": "^POST$", "path": "^/agents/agentic-engineer/mail-reader$"}}},
				}},
			},
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns",
				}}},
				"toPorts": []any{map[string]any{
					"ports": []any{map[string]any{"port": "53", "protocol": "UDP"}, map[string]any{"port": "53", "protocol": "TCP"}},
					"rules": map[string]any{"dns": append(names, map[string]any{"matchPattern": "*.cluster.local"})},
				}},
			},
		},
	}; !reflect.DeepEqual(policies[mailReplies], want) {
		t.Fatalf("the mail program must reach only the mail server, its one agent and their names, got %v", policies[mailReplies])
	}
	// The server admits one more namespace than the check may reach: Crossplane's,
	// for the settings provider alone.
	const settingsProvider = "devantler-tech-provider-stalwart"
	unadmittedNamespaces := map[string]any{"matchExpressions": notIn("k8s:io.kubernetes.pod.namespace", "private-mail", "crossplane-system")}
	if want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{
			"app.kubernetes.io/name":                  mailboxPublisher,
			"k8s:io.cilium.k8s.policy.serviceaccount": mailboxPublisher,
		}},
		"egress": []any{
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": "openbao",
					"app.kubernetes.io/name":          "openbao",
				}}},
				"toPorts": tcp("8200"),
			},
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": "kube-system",
					"k8s-app":                         "kube-dns",
				}}},
				"toPorts": []any{map[string]any{
					"ports": []any{
						map[string]any{"port": "53", "protocol": "UDP"},
						map[string]any{"port": "53", "protocol": "TCP"},
					},
					"rules": map[string]any{"dns": []any{map[string]any{
						"matchName": "openbao-active.openbao.svc.cluster.local",
					}}},
				}},
			},
		},
	}; !reflect.DeepEqual(policies[mailboxPublisherPolicy], want) {
		t.Fatalf("the sandbox publisher policy must select only its identity and admit only its OpenBao connection and DNS lookup\n got: %v\nwant: %v", policies[mailboxPublisherPolicy], want)
	}
	if want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"app": "private-mail"}},
		"egress": []any{
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
					"k8s:io.kubernetes.pod.namespace": "private-mail", "app.kubernetes.io/name": "private-mail-dex-relay",
				}}},
				"toPorts": tcp("8443"),
			},
		},
	}; !reflect.DeepEqual(policies[oidcEgress], want) {
		t.Fatalf("the mail server's Dex policy must admit only the relay listener\n got: %v\nwant: %v", policies[oidcEgress], want)
	}

	if want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"app": driftCheck}},
		"egress":           []any{map[string]any{"toEndpoints": pods("private-mail"), "toPorts": tcp("8082")}},
		"egressDeny": []any{
			map[string]any{"toEntities": notPods},
			map[string]any{"toEndpoints": []any{otherNamespaces}},
		},
	}; !reflect.DeepEqual(policies[driftCheck], want) {
		t.Fatalf("the check may reach only the private proxy\n got: %v\nwant: %v", policies[driftCheck], want)
	}

	server := policies["private-mail"]
	if !reflect.DeepEqual(server["endpointSelector"], map[string]any{"matchLabels": map[string]any{"app": "private-mail"}}) {
		t.Fatal("the server's policy must select the server")
	}
	if want := append(webIngress("8081"),
		map[string]any{"fromCIDR": []any{"10.0.1.250/32"}, "toPorts": tcp("1025", "1587", "1465", "1993")},
		map[string]any{"fromEndpoints": pods(driftCheck), "toPorts": tcp("8082")},
		map[string]any{"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{
			"k8s:io.kubernetes.pod.namespace": "crossplane-system", "pkg.crossplane.io/provider": settingsProvider,
		}}}, "toPorts": tcp("8082")},
	); !reflect.DeepEqual(server["ingress"], want) {
		t.Fatalf("only check pods and the settings provider may reach the private proxy\n got: %v\nwant: %v", server["ingress"], want)
	}
	// Without its denies the port is open to the node's own processes, which
	// Cilium always admits, and to whatever a namespace-wide policy grants.
	if want := []any{
		map[string]any{"fromEntities": []any{"all"}, "toPorts": tcp("8080", "18080", "18081")},
		map[string]any{"fromEntities": notPods, "toPorts": tcp("8082")},
		map[string]any{"fromEndpoints": []any{
			unadmittedNamespaces,
			map[string]any{
				"matchLabels":      map[string]any{"k8s:io.kubernetes.pod.namespace": "private-mail"},
				"matchExpressions": notIn("k8s:app", driftCheck),
			},
			map[string]any{
				"matchLabels":      map[string]any{"k8s:io.kubernetes.pod.namespace": "crossplane-system"},
				"matchExpressions": notIn("k8s:pkg.crossplane.io/provider", settingsProvider),
			},
		}, "toPorts": tcp("8082")},
	}; !reflect.DeepEqual(server["ingressDeny"], want) {
		t.Fatalf("every source but the check's and the settings provider's pods must stay denied\n got: %v\nwant: %v", server["ingressDeny"], want)
	}
}

// A failed run, a run that never finishes and a check that no longer exists are
// reported by the platform's CronJob failure detector, which must be able to see
// them: the first failure must alert, and one late hourly run must not.
func TestDriftCheckIsWatched(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(root(), "k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var detector struct {
		Spec struct {
			JobTemplate struct {
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Env []struct{ Name, Value string }
							}
						}
					}
				}
			} `yaml:"jobTemplate"`
		}
	}
	if err := yaml.Unmarshal(raw, &detector); err != nil {
		t.Fatal(err)
	}
	var watched []string
	for _, container := range detector.Spec.JobTemplate.Spec.Template.Spec.Containers {
		for _, variable := range container.Env {
			if variable.Name == "WATCH" {
				watched = append(watched, strings.Fields(variable.Value)...)
			}
		}
	}
	found := 0
	for _, entry := range watched {
		target, tuning, _ := strings.Cut(entry, ":")
		if target != "private-mail/"+driftCheck {
			continue
		}
		found++
		threshold, stale, _ := strings.Cut(tuning, ":")
		seconds, err := strconv.Atoi(stale)
		if threshold != "1" || err != nil || seconds <= 2*60*60 || seconds > 3*60*60 {
			t.Fatalf("the first failed run must alert, and two missed runs too, got %s", entry)
		}
	}
	if found != 1 {
		t.Fatalf("the detector must watch the check once, got %d entries", found)
	}
	objects := render(t, "k8s/providers/hetzner/infrastructure/controllers")
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		grants := 0
		for _, item := range objects {
			metadata, _ := item["metadata"].(map[string]any)
			if item["kind"] == kind && metadata["name"] == "cronjob-failure-alert" {
				grants++
			}
		}
		if grants != 1 {
			t.Fatalf("the detector cannot read the check without its %s", kind)
		}
	}
}
