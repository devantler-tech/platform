package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"reflect"
	"strings"
)

type pairedRestoreRevision struct {
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
}

// The protected run records these identities when it creates the namespace,
// isolation policy and restored database clusters.
type pairedRestoreAuthority struct {
	NamespaceUID string                `json:"namespaceUid"`
	Policy       pairedRestoreRevision `json:"policy"`
	Portal       pairedRestoreRevision `json:"portal"`
	Identity     pairedRestoreRevision `json:"identity"`
}

type pairedRestoreService struct {
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

// Field order is part of the JSON digest produced by the portal's replay job.
type pairedRestoreBinding struct {
	Run             string                `json:"run"`
	NamespaceUID    string                `json:"namespaceUid"`
	PolicySHA256    string                `json:"policySha256"`
	Policy          pairedRestoreRevision `json:"policy"`
	Portal          pairedRestoreRevision `json:"portal"`
	Identity        pairedRestoreRevision `json:"identity"`
	PortalService   pairedRestoreService  `json:"portalService"`
	IdentityService pairedRestoreService  `json:"identityService"`
}

func readPairedRestoreAuthority(input io.Reader) (pairedRestoreAuthority, error) {
	var authority pairedRestoreAuthority
	if !readPairedRestoreInput(input, &authority) || !authority.valid() {
		return pairedRestoreAuthority{}, errRefused
	}
	return authority, nil
}

func readPairedRestoreInput(input io.Reader, dst any) bool {
	return readBoundedPairedRestoreInput(input, dst, 16<<10)
}

func readBoundedPairedRestoreInput(input io.Reader, dst any, limit int64) bool {
	data, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || int64(len(data)) > limit {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
}

func (a pairedRestoreAuthority) valid() bool {
	return distinctPairedResourceUIDs(a.NamespaceUID, a.Policy.UID, a.Portal.UID, a.Identity.UID) &&
		a.Policy.valid() && a.Portal.valid() && a.Identity.valid()
}

func (r pairedRestoreRevision) valid() bool { return r.Generation > 0 && r.Generation < 1<<53 }

// Read the signed run's installed objects. Use the rendered policy as the
// expected isolation spec and check it last, after both private routes.
func (k client) bindPairedRestore(run string, authority pairedRestoreAuthority) (pairedRestoreBinding, error) {
	if !digits.MatchString(run) || !authority.valid() {
		return pairedRestoreBinding{}, errRefused
	}
	ns := pairedRestoreNamespace + run
	namespace, err := k.get("", "namespaces", ns)
	if err != nil || !validPairedRestoreNamespace(run, namespace) || str(namespace, "metadata", "uid") != authority.NamespaceUID {
		return pairedRestoreBinding{}, refuseObject("namespace", err)
	}
	if _, err := k.pairedRestoreCluster(run, ns, "portal-restore", authority.Portal); err != nil {
		return pairedRestoreBinding{}, err
	}
	if _, err := k.pairedRestoreCluster(run, ns, "identity-restore", authority.Identity); err != nil {
		return pairedRestoreBinding{}, err
	}
	portal, err := k.get(ns, "services", "portal-restore-rw")
	if err != nil || !pairedServiceRoutesTo(portal, run, ns, "portal-restore-rw", pairedPortalPort, pairedPortalPort, pairedPortalSelector()) ||
		!pairedClusterOwns(portal, "portal-restore", authority.Portal.UID) {
		return pairedRestoreBinding{}, refuseObject("portal-service", err)
	}
	identity, err := k.get(ns, "services", "accounts-restore")
	if err != nil || !pairedServiceRoutesTo(identity, run, ns, "accounts-restore", pairedProviderServicePort, pairedProviderPort, pairedIdentitySelector(run)) {
		return pairedRestoreBinding{}, refuseObject("identity-service", err)
	}
	portalRef, identityRef := pairedServiceRef(portal), pairedServiceRef(identity)
	if !distinctPairedResourceUIDs(authority.NamespaceUID, authority.Policy.UID, authority.Portal.UID, authority.Identity.UID, portalRef.UID, identityRef.UID) {
		return pairedRestoreBinding{}, refusal{"reused-uid"}
	}
	spec, err := k.pairedRestorePolicy(run, ns, authority.Policy)
	if err != nil {
		return pairedRestoreBinding{}, err
	}
	canonical, err := json.Marshal(spec)
	if err != nil || k.ctx.Err() != nil {
		return pairedRestoreBinding{}, errRefused
	}
	return pairedRestoreBinding{
		Run: run, NamespaceUID: authority.NamespaceUID, PolicySHA256: pairedPolicyDigest(canonical),
		Policy: authority.Policy, Portal: authority.Portal, Identity: authority.Identity,
		PortalService: portalRef, IdentityService: identityRef,
	}, nil
}

func (k client) pairedRestorePolicy(run, namespace string, revision pairedRestoreRevision) (object, error) {
	policy, err := k.get(namespace, "ciliumnetworkpolicies.cilium.io", isolationPolicy)
	spec, _ := value(policy, "spec").(object)
	if err != nil || !matchesPairedResource(policy, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, isolationPolicy) ||
		!revision.matches(policy) || !reflect.DeepEqual(spec, pairedRestoreIsolation()) {
		return nil, refuseObject("isolation-policy", err)
	}
	return spec, nil
}

func distinctPairedResourceUIDs(ids ...string) bool {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !uuid.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func matchesPairedResource(o object, version, kind, run, namespace, name string) bool {
	return str(o, "apiVersion") == version && str(o, "kind") == kind &&
		str(o, "metadata", "namespace") == namespace && str(o, "metadata", "name") == name &&
		str(o, "metadata", "labels", ownerKey) == run && value(o, "metadata", "deletionTimestamp") == nil
}

func (r pairedRestoreRevision) matches(o object) bool {
	return str(o, "metadata", "uid") == r.UID && value(o, "metadata", "generation") == float64(r.Generation)
}

func (k client) pairedRestoreCluster(run, namespace, name string, revision pairedRestoreRevision) (object, error) {
	cluster, err := k.get(namespace, "clusters.postgresql.cnpg.io", name)
	if err != nil || !matchesPairedResource(cluster, "postgresql.cnpg.io/v1", "Cluster", run, namespace, name) ||
		!revision.matches(cluster) || !ready(cluster, "Ready") {
		return nil, refuseObject(name, err)
	}
	return cluster, nil
}

func pairedServiceRoutesTo(service object, run, namespace, name string, port, targetPort int, selector object) bool {
	externalIPs, _ := value(service, "spec", "externalIPs").([]any)
	ports, _ := value(service, "spec", "ports").([]any)
	ref := pairedServiceRef(service)
	version := ref.ResourceVersion
	if !matchesPairedResource(service, "v1", "Service", run, namespace, name) ||
		!uuid.MatchString(ref.UID) || version == "" || len(version) > 256 || strings.ContainsAny(version, " \t\r\n\x00") ||
		str(service, "spec", "type") != "ClusterIP" || net.ParseIP(str(service, "spec", "clusterIP")) == nil ||
		len(externalIPs) != 0 || !reflect.DeepEqual(value(service, "spec", "selector"), selector) || len(ports) != 1 {
		return false
	}
	route, _ := ports[0].(object)
	return value(route, "port") == float64(port) && value(route, "targetPort") == float64(targetPort) && str(route, "protocol") == "TCP"
}

func pairedClusterOwns(resource object, cluster, clusterUID string) bool {
	owners, _ := value(resource, "metadata", "ownerReferences").([]any)
	for _, item := range owners {
		owner, _ := item.(object)
		if owner["controller"] == true {
			return str(owner, "apiVersion") == "postgresql.cnpg.io/v1" && str(owner, "kind") == "Cluster" &&
				str(owner, "name") == cluster && str(owner, "uid") == clusterUID
		}
	}
	return false
}

func pairedServiceRef(service object) pairedRestoreService {
	return pairedRestoreService{UID: str(service, "metadata", "uid"), ResourceVersion: str(service, "metadata", "resourceVersion")}
}

func pairedPolicyDigest(canonical []byte) string {
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}
