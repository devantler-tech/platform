package main

import (
	"context"
	"errors"
	"strings"
)

func (c client) verifyRustFSReplicaSetControllerMode(ctx context.Context) error {
	const namespace, component = "kube-system", "kube-controller-manager"
	pods, err := c.list(ctx, "pods", namespace)
	if err != nil {
		return err
	}
	nodes := map[string]bool{}
	for _, pod := range pods {
		if text(pod, "metadata", "labels", "component") != component {
			continue
		}
		node := text(pod, "spec", "nodeName")
		if !recoveredNativeObject(pod, "v1", "Pod", namespace) || !strings.HasPrefix(node, "prod-control-plane-") ||
			!kubeName.MatchString(node) || nodes[node] ||
			!conditionsTrue(valueObject(pod, "status"), "Ready") || !rustFSControllerUsesServiceAccount(pod, component) {
			return errRustFSCopy
		}
		nodes[node] = true
	}
	if len(nodes) != 3 {
		return errRustFSCopy
	}
	const account = "replicaset-controller"
	sa, err := c.get(ctx, "serviceaccount", namespace, account, false)
	if err != nil || !recoveredNativeObject(sa, "v1", "ServiceAccount", namespace) || text(sa, "metadata", "name") != account {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}

func rustFSControllerUsesServiceAccount(pod object, component string) bool {
	containers, _ := value(pod, "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != component {
		return false
	}
	const flag = "--use-service-account-credentials"
	matches := 0
	for _, field := range []string{"command", "args"} {
		args, _ := value(container, field).([]any)
		for _, raw := range args {
			arg, _ := raw.(string)
			if arg != flag && !strings.HasPrefix(arg, flag+"=") {
				continue
			}
			if arg != flag && arg != flag+"=true" {
				return false
			}
			matches++
		}
	}
	return matches == 1
}
