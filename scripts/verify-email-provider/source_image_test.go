package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheDeclaredImageDecidesTheServer(t *testing.T) {
	const name = "ghcr.io/devantler-tech/platform-private-mail-bootstrap"
	const digest = "@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	for declared, want := range map[string]string{
		"":                     name + digest,
		name:                   "",
		name + "-candidate":    name + "-candidate" + digest,
		"ghcr.io/example/mail": "",
	} {
		t.Chdir(t.TempDir())
		path := "k8s/bases/infrastructure/stalwart/administration/kustomization.yaml"
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		newName := ""
		if declared != "" {
			newName = "    newName: " + declared + "\n"
		}
		if err := os.WriteFile(path, []byte("images:\n  - name: "+name+"\n"+newName+"    digest: "+digest[1:]+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := sourceImage(); got != want || (err == nil) != (want != "") {
			t.Errorf("newName %q gives %q, %v", declared, got, err)
		}
	}
}
