package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPublisherOnlyMountsTheVerifiedReceipt(t *testing.T) {
	job, err := publisherJob("123", "2000-01-02")
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if job.Name != publisher+"-123" || job.Namespace != namespace || spec.ServiceAccountName != publisher ||
		spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.SecurityContext.FSGroup != nil {
		t.Fatal("publisher Job does not have the dedicated identity and isolated mounts")
	}
	identity := spec.SecurityContext
	if identity.RunAsUser == nil || *identity.RunAsUser != 10001 ||
		identity.RunAsGroup == nil || *identity.RunAsGroup != 10001 ||
		identity.SupplementalGroupsPolicy == nil || *identity.SupplementalGroupsPolicy != corev1.SupplementalGroupsPolicyStrict ||
		!slices.Equal(identity.SupplementalGroups, []int64{2000}) {
		t.Fatal("publisher must use its own identity with only the receipt group")
	}
	container := spec.Containers[0]
	if len(container.Args) != 7 || !strings.Contains(container.Args[0], "BOOKKEEPER_SANDBOX_SEED=PASS") ||
		!slices.Equal(container.Args[1:], []string{publisher, openbaoOrigin, "/tmp/seed-jwt", receiptPath, "2000-01-02", "/tmp"}) {
		t.Fatal("the Job does not run the protected publisher with the fixed endpoint and receipt")
	}
	if !slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "receipt" && m.MountPath == receiptPath && m.ReadOnly &&
			m.SubPath == "bookkeeper-sandbox-enrollment/bookkeeper-sandbox-mail.json"
	}) || !slices.ContainsFunc(spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == "receipt" && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ReadOnly &&
			v.PersistentVolumeClaim.ClaimName == storeClaim
	}) {
		t.Fatal("the publisher must mount only the receipt file from the read-only claim")
	}
	if _, err := publisherJob("123", "2026-02-31"); err == nil {
		t.Fatal("invalid fixture date accepted")
	}
}

func readyEnrollmentPod() *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: mailPod, Namespace: namespace, UID: "mail-pod",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: namespace, Controller: &controller}},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name:         "configure",
				Args:         []string{"--bookkeeper-sandbox-mailbox", "--bookkeeper-sandbox-enrollment-dir=" + enrollmentDir},
				VolumeMounts: []corev1.VolumeMount{{Name: "store", MountPath: storePath}},
			}},
			Volumes: []corev1.Volume{{
				Name:         "store",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: storeClaim}},
			}},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "configure", ContainerID: "containerd://sandbox-initializer",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
}

func TestEnrollmentRequiresTheCompletedInitializerForTheExactStore(t *testing.T) {
	pod := readyEnrollmentPod()
	if enrollmentInitializer(pod) != "containerd://sandbox-initializer" {
		t.Fatal("ready mail initializer for the expected enrollment was refused")
	}
	for name, modify := range map[string]func(*corev1.Pod){
		"wrong claim": func(p *corev1.Pod) { p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "another-store" },
		"disabled account": func(p *corev1.Pod) {
			c := &p.Spec.InitContainers[0]
			c.Args = append(c.Args, "--bookkeeper-sandbox-mailbox=false")
		},
		"wrong receipt directory": func(p *corev1.Pod) {
			p.Spec.InitContainers[0].Args[1] = "--bookkeeper-sandbox-enrollment-dir=/tmp/enrollment"
		},
		"incomplete": func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].State.Terminated = nil },
		"missing runtime identity": func(p *corev1.Pod) {
			p.Status.InitContainerStatuses[0].ContainerID = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			probe := pod.DeepCopy()
			modify(probe)
			if enrollmentInitializer(probe) != "" {
				t.Fatal("publisher would start against a different or incomplete enrollment")
			}
		})
	}
}

func TestPublishRequiresCurrentStagedEnrollment(t *testing.T) {
	const staged = "BOOKKEEPER_SANDBOX_ENROLLMENT=STAGED\n"
	for _, tc := range []struct {
		name        string
		logs        string
		change      func(*corev1.Pod)
		wantPublish bool
	}{
		{name: "verified", logs: "configuration verified\n" + staged, wantPublish: true},
		{name: "unverified", logs: "BOOKKEEPER_SANDBOX_ENROLLMENT=UNVERIFIED\n"},
		{name: "no verdict", logs: "configuration verified\n"},
		{name: "conflicting verdict", logs: staged + "BOOKKEEPER_SANDBOX_ENROLLMENT=UNVERIFIED\n"},
		{name: "duplicate verdict", logs: staged + staged},
		{name: "replaced pod", logs: staged, change: func(p *corev1.Pod) { p.UID = "replacement-pod" }},
		{name: "restarted initializer", logs: staged, change: func(p *corev1.Pod) {
			p.Status.InitContainerStatuses[0].ContainerID = "containerd://replacement"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, data []byte, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), data, mode); err != nil {
					t.Fatal(err)
				}
			}
			writePod := func(name string, pod *corev1.Pod) {
				t.Helper()
				data, err := json.Marshal(pod)
				if err != nil {
					t.Fatal(err)
				}
				write(name, data, 0600)
			}
			before := readyEnrollmentPod()
			after := before.DeepCopy()
			if tc.change != nil {
				tc.change(after)
			}
			writePod("before", before)
			writePod("after", after)
			write("verdict", []byte(tc.logs), 0600)
			write("kubectl", []byte(`#!/bin/bash
set -eu
case "$4 $5" in
  'get pod')
    if [[ -e "$FIXTURE/log-read" ]]; then cat "$FIXTURE/after"; else cat "$FIXTURE/before"; fi
    ;;
  'logs private-mail-0')
    [[ "$6" == "--container=configure" ]] || exit 3
    touch "$FIXTURE/log-read"
    cat "$FIXTURE/verdict"
    ;;
  'create -f')
    touch "$FIXTURE/created"
    printf '%s\n' '{"metadata":{"name":"bookkeeper-sandbox-mail-seed-123","namespace":"private-mail","uid":"job"}}'
    ;;
  'get job')
    printf '%s\n' '{"metadata":{"uid":"job"},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}'
    ;;
  *) exit 3 ;;
esac
`), 0700)
			t.Setenv("FIXTURE", dir)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := publish(t.Context(), "123", "2000-01-02")
			_, created := os.Stat(filepath.Join(dir, "created"))
			if (err == nil) != tc.wantPublish || (created == nil) != tc.wantPublish {
				t.Fatalf("publisher result %v, job creation %v, want publish %t", err, created, tc.wantPublish)
			}
		})
	}
}
