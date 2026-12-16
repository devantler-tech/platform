package main

import (
	"slices"
	"strings"
)

func corootPrometheusNativeSourceReadAllowed(program string, args ...string) bool {
	if program == "git" {
		return inventoryReadAllowed(program, args...)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	const namespace = "--namespace=" + corootPrometheusNamespace
	tail := args[4:]
	switch args[3] {
	case "coroots.coroot.com":
		return slices.Equal(tail, []string{"coroot", "--output=json", namespace})
	case "deployment":
		return slices.Equal(tail, []string{corootPrometheusDeployment, "--output=json", namespace})
	case "persistentvolumeclaim":
		return slices.Equal(tail, []string{corootPrometheusClaim, "--output=json", namespace})
	case "replicaset":
		return strings.HasPrefix(tail[0], corootPrometheusDeployment+"-") &&
			kubeName.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json", namespace})
	case "persistentvolume":
		return benchmarkDynamicVolume.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json"})
	case "pods":
		return slices.Equal(tail, []string{"--output=json", namespace})
	case "volumeattachments.storage.k8s.io":
		return slices.Equal(tail, []string{"--output=json"})
	}
	return false
}
