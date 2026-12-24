package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

const elasticServiceBaselineAnnotation = "storage.platform.devantler.tech/elastic-service-baseline"

var errElasticServiceContinuity = errors.New("service continuity outside the elastic worker is unproven")

type elasticEndpointGroup struct {
	service       [2]string
	family, ports string
}

type elasticServiceBaseline struct {
	NodeUID, BootID, Owner string
	Routes                 []elasticServiceRoute
}

type elasticServiceRoute struct {
	Service       benchmarkResource
	Family, Ports string
}

// Keep requiring ready peers for the routes captured before eviction. Every
// currently affected route must belong to that record, which survives removal
// of the target Pod's EndpointSlice entry.
func verifyElasticServiceEndpoints(e elasticEvacuation, nodes map[string]object) error {
	target := e.Target
	raw := text(nodes[target.Node], "metadata", "annotations", elasticServiceBaselineAnnotation)
	baseline, err := decodeElasticServiceBaseline(raw, target)
	if err != nil {
		return err
	}
	affected, remaining, err := readElasticServiceRoutes(e, nodes)
	if err != nil {
		return err
	}
	recorded := make(map[elasticServiceRoute]bool, len(baseline.Routes))
	for _, route := range baseline.Routes {
		recorded[route] = true
	}
	if err := verifyElasticServiceRoutes(affected, recorded); err != nil {
		return err
	}
	return verifyElasticServiceRoutes(recorded, remaining)
}

func decodeElasticServiceBaseline(raw string, target elasticEvacuationTarget) (elasticServiceBaseline, error) {
	var baseline elasticServiceBaseline
	if len(raw) > 65536 || json.Unmarshal([]byte(raw), &baseline) != nil || baseline.Routes == nil ||
		baseline.NodeUID != target.NodeUID || baseline.BootID != target.BootID || baseline.Owner != target.Ownership {
		return elasticServiceBaseline{}, errElasticServiceContinuity
	}
	canonical, err := json.Marshal(baseline)
	if err != nil || string(canonical) != raw || !slices.IsSortedFunc(baseline.Routes, compareElasticServiceRoutes) ||
		len(slices.Compact(slices.Clone(baseline.Routes))) != len(baseline.Routes) {
		return elasticServiceBaseline{}, errElasticServiceContinuity
	}
	return baseline, nil
}

func captureElasticServiceBaseline(e elasticEvacuation, nodes map[string]object) (string, error) {
	affected, remaining, err := readElasticServiceRoutes(e, nodes)
	if err != nil {
		return "", err
	}
	if err := verifyElasticServiceRoutes(affected, remaining); err != nil {
		return "", err
	}
	target := e.Target
	routes := slices.SortedFunc(maps.Keys(affected), compareElasticServiceRoutes)
	if routes == nil {
		routes = []elasticServiceRoute{}
	}
	raw, err := json.Marshal(elasticServiceBaseline{NodeUID: target.NodeUID, BootID: target.BootID, Owner: target.Ownership, Routes: routes})
	if err != nil || len(raw) > 65536 {
		return "", errElasticServiceContinuity
	}
	return string(raw), nil
}

func compareElasticServiceRoutes(a, b elasticServiceRoute) int {
	return cmp.Or(cmp.Compare(a.Service.Namespace, b.Service.Namespace), cmp.Compare(a.Service.Name, b.Service.Name),
		cmp.Compare(a.Service.UID, b.Service.UID), cmp.Compare(a.Family, b.Family), cmp.Compare(a.Ports, b.Ports))
}

func verifyElasticServiceRoutes(required, remaining map[elasticServiceRoute]bool) error {
	for route := range required {
		if !remaining[route] {
			return errElasticServiceContinuity
		}
	}
	return nil
}

func readElasticServiceRoutes(e elasticEvacuation, nodes map[string]object) (affected, remaining map[elasticServiceRoute]bool, err error) {
	if e.Services == nil || e.EndpointSlices == nil || e.Storage.pods == nil {
		return nil, nil, errElasticServiceContinuity
	}
	services := make(map[[2]string]object, len(e.Services))
	for _, service := range e.Services {
		key := [2]string{text(service, "metadata", "namespace"), text(service, "metadata", "name")}
		if key[0] == "" || key[1] == "" || text(service, "metadata", "uid") == "" || services[key] != nil {
			return nil, nil, errElasticServiceContinuity
		}
		services[key] = service
	}
	pods := make(map[string]object, len(e.Storage.pods))
	for _, pod := range e.Storage.pods {
		uid := text(pod, "metadata", "uid")
		if uid == "" || pods[uid] != nil {
			return nil, nil, errElasticServiceContinuity
		}
		pods[uid] = pod
	}
	targetAddresses := elasticWorkerAddresses(nodes[e.Target.Node], e.Storage.pods, e.Target.Node)
	affected, remaining = map[elasticServiceRoute]bool{}, map[elasticServiceRoute]bool{}
	for _, slice := range e.EndpointSlices {
		group, err := elasticServiceEndpointGroup(slice)
		if err != nil {
			return nil, nil, err
		}
		rawEndpoints, present := slice["endpoints"]
		endpoints, isList := rawEndpoints.([]any)
		// Kubernetes serializes an empty nil endpoint list as null.
		// Like an empty array, it supplies no affected or ready route.
		if !present || (rawEndpoints != nil && !isList) {
			return nil, nil, errElasticServiceContinuity
		}
		service, owner := services[group.service], elasticController(slice)
		route := elasticServiceRoute{Service: benchmarkIdentity(service), Family: group.family, Ports: group.ports}
		owned := service != nil && value(service, "metadata", "deletionTimestamp") == nil &&
			value(slice, "metadata", "deletionTimestamp") == nil && text(owner, "apiVersion") == "v1" &&
			text(slice, "metadata", "labels", "endpointslice.kubernetes.io/managed-by") == "endpointslice-controller.k8s.io" &&
			text(owner, "kind") == "Service" && text(owner, "name") == group.service[1] && text(owner, "uid") == text(service, "metadata", "uid")
		for _, raw := range endpoints {
			endpoint, ok := raw.(object)
			if !ok {
				return nil, nil, errElasticServiceContinuity
			}
			pod := pods[text(endpoint, "targetRef", "uid")]
			node := text(endpoint, "nodeName")
			addresses, _ := endpoint["addresses"].([]any)
			if node == e.Target.Node || text(pod, "spec", "nodeName") == e.Target.Node || elasticContainsAddress(addresses, targetAddresses) {
				if !owned || text(service, "spec", "externalTrafficPolicy") == "Local" {
					return nil, nil, errElasticServiceContinuity
				}
				// A purely node-local ClusterIP, such as Hubble's peer
				// service, never uses a departing node's endpoint for
				// clients on surviving nodes. Workload eviction is proven
				// separately before checking service continuity.
				if elasticInternalNodeLocalService(service) {
					continue
				}
				affected[route] = true
				continue
			}
			if owned && text(service, "spec", "externalTrafficPolicy") != "Local" &&
				elasticReadyPeerEndpoint(endpoint, pod, nodes[node], group.service[0], addresses) {
				remaining[route] = true
			}
		}
	}
	return affected, remaining, nil
}

func elasticInternalNodeLocalService(service object) bool {
	ip := text(service, "spec", "clusterIP")
	raw := value(service, "spec", "externalIPs")
	externalIPs, ok := raw.([]any)
	return text(service, "spec", "type") == "ClusterIP" && ip != "" && ip != "None" &&
		text(service, "spec", "internalTrafficPolicy") == "Local" && (raw == nil || ok && len(externalIPs) == 0)
}

func elasticServiceEndpointGroup(slice object) (elasticEndpointGroup, error) {
	var group elasticEndpointGroup
	group.service = [2]string{text(slice, "metadata", "namespace"), text(slice, "metadata", "labels", "kubernetes.io/service-name")}
	group.family = text(slice, "addressType")
	if group.family != "IPv4" && group.family != "IPv6" && group.family != "FQDN" {
		return group, errors.New("unknown service endpoint address type")
	}
	ports, _ := slice["ports"].([]any)
	names := make([]string, 0, len(ports))
	for _, raw := range ports {
		port, ok := raw.(object)
		if !ok {
			return group, errors.New("invalid service endpoint port")
		}
		protocol := text(port, "protocol")
		if protocol == "" {
			protocol = "TCP"
		}
		names = append(names, protocol+":"+text(port, "name"))
	}
	slices.Sort(names)
	group.ports = strings.Join(names, ",")
	return group, nil
}

func elasticReadyPeerEndpoint(endpoint, pod, node object, namespace string, addresses []any) bool {
	return pod != nil && text(endpoint, "targetRef", "kind") == "Pod" && text(endpoint, "targetRef", "namespace") == namespace &&
		text(pod, "metadata", "namespace") == namespace && text(pod, "metadata", "name") == text(endpoint, "targetRef", "name") &&
		value(pod, "metadata", "deletionTimestamp") == nil && text(pod, "spec", "nodeName") == text(endpoint, "nodeName") &&
		ready(valueObject(pod, "status")) && ready(valueObject(node, "status")) && value(node, "spec", "unschedulable") != true &&
		value(endpoint, "conditions", "ready") == true && value(endpoint, "conditions", "serving") != false &&
		value(endpoint, "conditions", "terminating") != true && elasticEndpointMatchesPod(addresses, pod)
}

func elasticEndpointMatchesPod(addresses []any, pod object) bool {
	known := make(map[string]bool)
	elasticAddPodAddresses(known, pod)
	return elasticContainsAddress(addresses, known)
}

func elasticWorkerAddresses(node object, pods []object, target string) map[string]bool {
	result := map[string]bool{}
	addresses, _ := value(node, "status", "addresses").([]any)
	for _, raw := range addresses {
		address, _ := raw.(object)
		if ip := text(address, "address"); ip != "" {
			result[ip] = true
		}
	}
	for _, pod := range pods {
		if text(pod, "spec", "nodeName") == target {
			elasticAddPodAddresses(result, pod)
		}
	}
	return result
}

func elasticAddPodAddresses(addresses map[string]bool, pod object) {
	if ip := text(pod, "status", "podIP"); ip != "" {
		addresses[ip] = true
	}
	podIPs, _ := value(pod, "status", "podIPs").([]any)
	for _, raw := range podIPs {
		address, _ := raw.(object)
		if ip := text(address, "ip"); ip != "" {
			addresses[ip] = true
		}
	}
}

func elasticContainsAddress(addresses []any, targetAddresses map[string]bool) bool {
	for _, raw := range addresses {
		if address, ok := raw.(string); ok && targetAddresses[address] {
			return true
		}
	}
	return false
}
