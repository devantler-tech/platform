package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestDefaultProfileRequiresOperatorCatalogueProvenance(t *testing.T) {
	profile := unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"annotations": map[string]any{"vm.kubevirt.io/os": "legacy"},
			"devices": map[string]any{
				"preferredDiskBus":        "sata",
				"preferredInterfaceModel": "e1000",
			},
		},
	}}
	profile.SetName("legacy")
	profile.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by":                          "virt-operator",
		"app.kubernetes.io/component":                           "kubevirt",
		"instancetype.kubevirt.io/common-instancetypes-version": "v1.6.0",
		"instancetype.kubevirt.io/vendor":                       "kubevirt.io",
	})
	if !defaultProfile("virtualmachineclusterpreferences", profile) {
		t.Fatal("reviewed catalogue profile rejected")
	}
	if defaultProfile("virtualmachines", profile) {
		t.Fatal("virtual machine accepted as a catalogue profile")
	}
	renamed := profile.DeepCopy()
	renamed.SetName("custom")
	if defaultProfile("virtualmachineclusterpreferences", *renamed) {
		t.Fatal("a profile with stock labels and an unreviewed name was accepted")
	}
	modified := profile.DeepCopy()
	if err := unstructured.SetNestedField(modified.Object, "virtio", "spec", "devices", "preferredDiskBus"); err != nil {
		t.Fatal(err)
	}
	if defaultProfile("virtualmachineclusterpreferences", *modified) {
		t.Fatal("a stock profile with customized settings was accepted")
	}
	profile.SetFinalizers([]string{"example.com/retention"})
	if defaultProfile("virtualmachineclusterpreferences", profile) {
		t.Fatal("profile with a finalizer accepted")
	}
	profile.SetFinalizers(nil)
	labels := profile.GetLabels()
	delete(labels, "instancetype.kubevirt.io/vendor")
	profile.SetLabels(labels)
	if defaultProfile("virtualmachineclusterpreferences", profile) {
		t.Fatal("custom profile accepted")
	}
}

func TestVMPreflightReadsEveryPage(t *testing.T) {
	crd := unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true}}},
	}}
	crd.SetName("virtualmachines.kubevirt.io")

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/apis/kubevirt.io/v1/virtualmachines" {
			t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		reply := `{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineList","metadata":{"continue":"next"},"items":[]}`
		if request.URL.Query().Get("continue") != "" {
			reply = `{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineList","items":[{"metadata":{"namespace":"tenant","name":"vm"}}]}`
		}
		if _, err := io.WriteString(writer, reply); err != nil {
			t.Errorf("write virtual machine list response: %v", err)
		}
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	err = checkInstances(context.Background(), client, crd)
	if err == nil || !strings.Contains(err.Error(), "non-default object tenant/vm") {
		t.Fatalf("preflight failed to protect the virtual machine on the second page: %v", err)
	}
}
