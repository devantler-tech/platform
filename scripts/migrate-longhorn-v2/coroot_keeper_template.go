package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

var errKeeperTemplateAdoption = errors.New("the owned Keeper controller or its V2 claim template is unverified")

type keeperTemplateWitness struct {
	Controller, Coroot, Budget benchmarkResource
	Operator                   benchmarkResource
	Class, Revision            string
	SpecSHA256, TargetSHA256   string
	CorootSpecSHA256           string
	Members                    [3]corootKeeperMember
	Claims                     [3]benchmarkResource
}

func readKeeperTemplateWitness(ctx context.Context, c client, source string, disks []cnpgRecoveryDiskBinding) (keeperTemplateWitness, object, error) {
	var zero keeperTemplateWitness
	quorum, err := readCorootKeeperQuorum(ctx, c, source, disks)
	if err != nil {
		return zero, nil, err
	}
	cr, err := c.get(ctx, "coroots.coroot.com", corootKeeperNamespace, "coroot", false)
	if err != nil {
		return zero, nil, err
	}
	operator, err := c.get(ctx, "deployment", corootKeeperNamespace, "coroot-operator", false)
	if err != nil || !keeperTemplateOperatorReady(operator) {
		return zero, nil, errKeeperTemplateAdoption
	}
	set, err := c.get(ctx, "statefulset", corootKeeperNamespace, corootKeeperName, false)
	if err != nil || benchmarkIdentity(set) != quorum.Controller {
		return zero, nil, errKeeperTemplateAdoption
	}
	desired, err := keeperV2TemplateSpec(cr, set)
	if err != nil {
		return zero, nil, err
	}
	members := quorum.Members
	for i := range members {
		if !isolationUID.MatchString(quorum.V2Claims[i].UID) || quorum.Disks[i] != (corootKeeperProviderDisk{}) {
			return zero, nil, errKeeperTemplateAdoption
		}
		members[i].Leader = false
	}
	templates := value(set, "spec", "volumeClaimTemplates").([]any)
	class := text(templates[0].(object), "spec", "storageClassName")
	specSHA, err := keeperTemplateSHA(valueObject(set, "spec"))
	if err != nil {
		return zero, nil, err
	}
	targetSHA, err := keeperTemplateSHA(desired)
	if err != nil {
		return zero, nil, err
	}
	corootSHA, err := keeperTemplateSHA(valueObject(cr, "spec"))
	if err != nil {
		return zero, nil, err
	}
	return keeperTemplateWitness{
		Controller: quorum.Controller, Coroot: benchmarkIdentity(cr), Budget: quorum.Budget,
		Operator: benchmarkIdentity(operator),
		Class:    class, Revision: text(set, "status", "currentRevision"), CorootSpecSHA256: corootSHA,
		SpecSHA256: specSHA, TargetSHA256: targetSHA, Members: members, Claims: quorum.V2Claims,
	}, set, sourceCurrent(ctx, c.run, source)
}

func keeperTemplateSHA(data any) (string, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return "", errKeeperTemplateAdoption
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func keeperTemplateAdopted(before, after keeperTemplateWitness) bool {
	return before.Class == "hcloud" && after.Class == "longhorn-v2" &&
		before.Controller.Name == after.Controller.Name && before.Controller.UID != after.Controller.UID &&
		before.Coroot == after.Coroot && before.Budget == after.Budget && before.Operator == after.Operator &&
		before.CorootSpecSHA256 == after.CorootSpecSHA256 && before.Revision == after.Revision &&
		before.TargetSHA256 == after.SpecSHA256 && after.SpecSHA256 == after.TargetSHA256 &&
		before.Members == after.Members && before.Claims == after.Claims
}

func keeperTemplateOperatorReady(deployment object) bool {
	if !recoveredNativeObject(deployment, "apps/v1", "Deployment", corootKeeperNamespace) ||
		text(deployment, "metadata", "name") != "coroot-operator" ||
		value(deployment, "metadata", "generation") != value(deployment, "status", "observedGeneration") ||
		value(deployment, "spec", "replicas") != float64(1) ||
		value(deployment, "status", "replicas") != float64(1) ||
		value(deployment, "status", "updatedReplicas") != float64(1) ||
		value(deployment, "status", "readyReplicas") != float64(1) ||
		value(deployment, "status", "availableReplicas") != float64(1) {
		return false
	}
	containers, _ := value(deployment, "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	return text(container, "name") == "operator" && text(container, "image") == "ghcr.io/coroot/coroot-operator:1.10.8"
}

// Keeper's operator pre-creates claims and preserves an existing StatefulSet's
// immutable templates. Prepare the replacement from the native current spec
// so the controller handback does not introduce a Pod template change.
func keeperV2TemplateSpec(cr, stateful object) (object, error) {
	storage := valueObject(cr, "spec", "clickhouse", "keeper", "storage")
	if !recoveredNativeObject(cr, "coroot.com/v1", "Coroot", corootKeeperNamespace) ||
		text(cr, "metadata", "name") != "coroot" || text(storage, "className") != "longhorn-v2" ||
		text(storage, "size") != corootKeeperDataSize ||
		!recoveredNativeObject(stateful, "apps/v1", "StatefulSet", corootKeeperNamespace) ||
		text(stateful, "metadata", "name") != corootKeeperName || !keeperTemplateOwnedByCoroot(stateful, cr) ||
		value(stateful, "spec", "replicas") != float64(3) ||
		text(stateful, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") != "Retain" ||
		text(stateful, "spec", "persistentVolumeClaimRetentionPolicy", "whenScaled") != "Retain" {
		return nil, errKeeperTemplateAdoption
	}
	spec, err := cloneRecoverySpec(value(stateful, "spec"))
	if err != nil {
		return nil, errKeeperTemplateAdoption
	}
	templates, _ := value(spec, "volumeClaimTemplates").([]any)
	if len(templates) != 1 {
		return nil, errKeeperTemplateAdoption
	}
	template, _ := templates[0].(object)
	claim := valueObject(template, "spec")
	class := text(claim, "storageClassName")
	if text(template, "metadata", "name") != "data" || !providerRWOFilesystem(template) ||
		(class != "hcloud" && class != "longhorn-v2") ||
		text(claim, "resources", "requests", "storage") != corootKeeperDataSize ||
		!absentOrEmptyString(value(claim, "volumeName")) || value(claim, "dataSource") != nil ||
		value(claim, "dataSourceRef") != nil {
		return nil, errKeeperTemplateAdoption
	}
	claim["storageClassName"] = "longhorn-v2"
	return spec, nil
}

func keeperTemplateOwnedByCoroot(stateful, cr object) bool {
	owners, _ := value(stateful, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	return text(owner, "apiVersion") == "coroot.com/v1" && text(owner, "kind") == "Coroot" &&
		text(owner, "name") == "coroot" && text(owner, "uid") == text(cr, "metadata", "uid") &&
		value(owner, "controller") == true
}
