package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

// The last rehearsal step copies this program into the cluster. It outgrew its
// limit unnoticed, because only a complete rehearsal reaches that step.
func TestSignInProgramFitsItsPod(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verify-paired-fixture")
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", path, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the program: %v\n%s", err, output)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > restoredSignInProgramLimit {
		t.Fatalf("the program is %d bytes, over its limit of %d", info.Size(), restoredSignInProgramLimit)
	}
	pod, err := restoredSignInPod(fixturePairedRun, "0123456789abcdef0123456789abcdef01234567", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	volume := value(pod, "spec", "volumes").([]any)[1].(object)
	room := resource.MustParse(str(volume, "emptyDir", "sizeLimit"))
	if room.Value() < restoredSignInProgramLimit {
		t.Fatalf("the pod has room for %d bytes, but the program may have %d", room.Value(), restoredSignInProgramLimit)
	}
}
