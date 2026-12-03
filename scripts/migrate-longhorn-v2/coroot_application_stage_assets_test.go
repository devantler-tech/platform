package main

import "testing"

func TestCorootApplicationStageProbeMountsOnlyTheDestination(t *testing.T) {
	run := "71234567890"
	source := "0123456789abcdef0123456789abcdef01234567"
	pod := corootApplicationStagePod(run, source, run, "prod-worker-1")

	spec := valueObject(pod, "spec")
	volumes, known := value(spec, "volumes").([]any)
	if !known || len(volumes) != 1 {
		t.Fatal("the stage probe must mount one volume")
	}
	destination, known := volumes[0].(object)
	if !known || text(destination, "name") != "destination" ||
		text(destination, "persistentVolumeClaim", "claimName") != corootApplicationStageClaimPrefix+run ||
		value(spec, "initContainers") != nil {
		t.Fatal("the stage probe must initialize only the new claim")
	}
	if value(spec, "securityContext", "fsGroup") != float64(65534) ||
		text(spec, "securityContext", "fsGroupChangePolicy") != "OnRootMismatch" {
		t.Fatal("the destination must be prepared for the Coroot runtime identity")
	}
}
