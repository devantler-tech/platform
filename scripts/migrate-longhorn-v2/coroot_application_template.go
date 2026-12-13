package main

import (
	"context"
	"errors"
	"strconv"
)

var errCorootApplicationTemplate = errors.New("the Coroot application StatefulSet cannot hand back its verified V2 claims")

type corootApplicationTemplateMember struct {
	Pod, Claim, PV, Volume benchmarkResource
	Process                corootClickHouseProcess
}

type corootApplicationTemplateWitness struct {
	Controller, Coroot, Budget, Service, Operator benchmarkResource
	Class, Revision                               string
	SpecSHA, TargetSHA, CorootSHA                 string
	Members                                       [2]corootApplicationTemplateMember
}

func corootApplicationV2TemplateSpec(cr, set object) (object, string, error) {
	storage := valueObject(cr, "spec", "storage")
	if !recoveredNativeObject(cr, "coroot.com/v1", "Coroot", corootApplicationNamespace) || text(cr, "metadata", "name") != "coroot" ||
		text(storage, "className") != "longhorn-v2" || text(storage, "size") != corootApplicationVolumeSize ||
		!corootApplicationControllerHasReadyMembers(set, 2) || !keeperTemplateOwnedByCoroot(set, cr) {
		return nil, "", errCorootApplicationTemplate
	}
	spec, err := cloneRecoverySpec(value(set, "spec"))
	if err != nil {
		return nil, "", err
	}
	templates, _ := value(spec, "volumeClaimTemplates").([]any)
	if len(templates) != 1 {
		return nil, "", errCorootApplicationTemplate
	}
	template, _ := templates[0].(object)
	claim := valueObject(template, "spec")
	class, size := text(claim, "storageClassName"), text(claim, "resources", "requests", "storage")
	if text(template, "metadata", "name") != "data" || !providerRWOFilesystem(template) ||
		!((class == "hcloud" && size == "2Gi") || (class == "longhorn-v2" && size == corootApplicationVolumeSize)) ||
		!absentOrEmptyString(value(claim, "volumeName")) || value(claim, "dataSource") != nil || value(claim, "dataSourceRef") != nil {
		return nil, "", errCorootApplicationTemplate
	}
	claim["storageClassName"] = "longhorn-v2"
	valueObject(claim, "resources", "requests")["storage"] = corootApplicationVolumeSize
	return spec, class, nil
}

func readCorootApplicationTemplateWitness(ctx context.Context, c client, source string, disks []cnpgRecoveryDiskBinding) (corootApplicationTemplateWitness, object, error) {
	var zero corootApplicationTemplateWitness
	if c.context != "admin@prod" {
		return zero, nil, errCorootApplicationTemplate
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return zero, nil, err
	}
	cr, err := c.get(ctx, "coroots.coroot.com", corootApplicationNamespace, "coroot", false)
	if err != nil {
		return zero, nil, err
	}
	operator, err := c.get(ctx, "deployment", corootApplicationNamespace, "coroot-operator", false)
	if err != nil || !keeperTemplateOperatorReady(operator) {
		return zero, nil, errors.Join(err, errCorootApplicationTemplate)
	}
	set, err := c.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil {
		return zero, nil, err
	}
	target, class, err := corootApplicationV2TemplateSpec(cr, set)
	if err != nil {
		return zero, nil, err
	}
	budget, err := c.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationBudgetMatches(budget, set, 2) {
		return zero, nil, errors.Join(err, errCorootApplicationTemplate)
	}
	service, err := c.get(ctx, "service", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationCutoverServiceMatches(service, set, benchmarkIdentity(service)) {
		return zero, nil, errors.Join(err, errCorootApplicationTemplate)
	}
	specSHA, specErr := keeperTemplateSHA(valueObject(set, "spec"))
	targetSHA, targetErr := keeperTemplateSHA(target)
	corootSHA, corootErr := keeperTemplateSHA(valueObject(cr, "spec"))
	if err := errors.Join(specErr, targetErr, corootErr); err != nil {
		return zero, nil, err
	}
	witness := corootApplicationTemplateWitness{
		Controller: benchmarkIdentity(set), Coroot: benchmarkIdentity(cr), Budget: benchmarkIdentity(budget),
		Service: benchmarkIdentity(service), Operator: benchmarkIdentity(operator), Class: class,
		Revision: text(set, "status", "currentRevision"), SpecSHA: specSHA, TargetSHA: targetSHA, CorootSHA: corootSHA,
	}
	for i := range witness.Members {
		member, err := readCorootApplicationTemplateMember(ctx, c, witness, i, disks)
		if err != nil {
			return zero, nil, err
		}
		witness.Members[i] = member
	}
	if witness.Members[0].Claim.UID == witness.Members[1].Claim.UID || witness.Members[0].Volume.UID == witness.Members[1].Volume.UID ||
		!verifyCorootApplicationEndpoints(ctx, c, witness.Service, witness.Members[0].Pod, witness.Members[1].Pod) {
		return zero, nil, errCorootApplicationTemplate
	}
	return witness, set, sourceCurrent(ctx, c.run, source)
}

func readCorootApplicationTemplateMember(ctx context.Context, c client, witness corootApplicationTemplateWitness,
	ordinal int, disks []cnpgRecoveryDiskBinding) (corootApplicationTemplateMember, error) {
	var zero corootApplicationTemplateMember
	name := (corootApplicationCutoverRecord{Stage: corootApplicationStageRecord{Ordinal: ordinal}}).name()
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil {
		return zero, err
	}
	r, err := readCorootApplicationCutoverRecord(cm, ordinal)
	if err != nil || r.Phase != "serving-v2" || r.Owner != witness.Coroot || r.Stage.Before.Budget != witness.Budget ||
		r.Stage.Before.Service != witness.Service || r.Stage.Before.Revision != witness.Revision {
		return zero, errors.Join(err, errCorootApplicationTemplate)
	}
	if err := verifiedCorootApplicationRun(ctx, c, r.AttemptRun, r.AttemptSource); err != nil {
		return zero, err
	}
	journal := corootApplicationCutoverJournal{client: c, record: r, identity: benchmarkIdentity(cm)}
	claim, err := journal.readBoundReplacement(ctx)
	if err != nil {
		return zero, err
	}
	pod, err := c.get(ctx, "pod", r.Serving.Namespace, r.Serving.Name, false)
	sources := r.Stage.Before
	sources.Controller = witness.Controller
	if err != nil || benchmarkIdentity(pod) != r.Serving || !corootApplicationClaimMountedPod(pod, sources, r.Serving.Name, r.Replacement.Name) {
		return zero, errors.Join(err, errCorootApplicationTemplate)
	}
	process, running := readCorootContainerProcess(pod, "coroot", corootApplicationImageID)
	if !running {
		return zero, errCorootApplicationTemplate
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, text(pod, "spec", "nodeName"), corootApplicationNamespace,
		corootApplicationVolumeSize, strconv.FormatUint(10*recoveryGiB, 10), disks, errCorootApplicationTemplate)
	if err != nil || pv != r.Stage.PV || volume != r.Stage.Volume {
		return zero, errors.Join(err, errCorootApplicationTemplate)
	}
	return corootApplicationTemplateMember{Pod: r.Serving, Claim: r.Replacement, PV: pv, Volume: volume, Process: process}, nil
}

func corootApplicationTemplateAdopted(before, after corootApplicationTemplateWitness) bool {
	return before.Class == "hcloud" && after.Class == "longhorn-v2" && before.Controller.Name == after.Controller.Name &&
		before.Controller.Namespace == after.Controller.Namespace && before.Controller.UID != after.Controller.UID &&
		before.Coroot == after.Coroot && before.Budget == after.Budget && before.Service == after.Service && before.Operator == after.Operator &&
		before.Revision == after.Revision && before.CorootSHA == after.CorootSHA &&
		before.TargetSHA == after.SpecSHA && before.TargetSHA == after.TargetSHA && before.Members == after.Members
}
