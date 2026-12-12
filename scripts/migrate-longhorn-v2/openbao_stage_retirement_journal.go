package main

import (
	"context"
	"encoding/json"

	"github.com/devantler-tech/platform/internal/strictjson"
)

type openBaoStageRetirementReceipt struct {
	Progress  openBaoStageRetirementProgress
	Run       string
	Source    string
	Admission [3]benchmarkFenceReceipt
}

type openBaoStageRetirementJournal struct {
	client  client
	name    string
	id      benchmarkResource
	receipt openBaoStageRetirementReceipt
	source  string
}

func openBaoStageRetirementJournalName(input openBaoStageRetirementInput) string {
	component := [2]string{"data", "audit"}[input.disk]
	return "longhorn-v2-openbao-retire-" + component + "-" + input.archivedRun
}

func readOpenBaoStageRetirementJournal(ctx context.Context, c client, input openBaoStageRetirementInput,
	target openBaoStorageRebind, serving, run, source string) (openBaoStageRetirementJournal, error) {
	var zero openBaoStageRetirementJournal
	name := openBaoStageRetirementJournalName(input)
	if c.context != "admin@prod" || !target.valid() || target.Run != input.archivedRun ||
		!validBenchmarkOwner(run, source) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errOpenBaoProviderStorage
	}
	cm, err := c.get(ctx, "configmap", openBaoPairJournalNamespace, name, true)
	if err != nil {
		return zero, err
	}
	journal := openBaoStageRetirementJournal{client: c, name: name, id: benchmarkIdentity(cm), source: source}
	if cm == nil {
		journal.receipt = openBaoStageRetirementReceipt{
			Progress: openBaoStageRetirementProgress{ArchiveRun: input.archivedRun, ServingRun: serving, Target: target},
			Run:      run, Source: source,
		}
		return journal, nil
	}
	payload := []byte(text(cm, "data", "record"))
	receipt := &journal.receipt
	if !recoveredNativeObject(cm, "v1", "ConfigMap", openBaoPairJournalNamespace) ||
		strictjson.Validate(payload, nil) != nil || json.Unmarshal(payload, receipt) != nil ||
		receipt.Progress.ArchiveRun != input.archivedRun || receipt.Progress.ServingRun != serving ||
		receipt.Progress.Target != target || !validBenchmarkOwner(receipt.Run, receipt.Source) ||
		text(cm, "metadata", "annotations", openBaoCopyFenceOwner) != receipt.Run+":"+receipt.Source {
		return zero, errOpenBaoProviderStorage
	}
	if receipt.Progress.Phase != openBaoStageRetired {
		if receipt.Run == run {
			return zero, errOpenBaoProviderStorage
		}
		if err := verifyInterruptedOpenBaoAttempt(ctx, c, receipt.Run, receipt.Source); err != nil {
			return zero, err
		}
	}
	return journal, nil
}

func (j openBaoStageRetirementJournal) current(ctx context.Context) (object, error) {
	expected, err := json.Marshal(j.receipt)
	if err != nil {
		return nil, err
	}
	actual, err := j.client.get(ctx, "configmap", openBaoPairJournalNamespace, j.name, false)
	if err != nil || !recoveredNativeObject(actual, "v1", "ConfigMap", openBaoPairJournalNamespace) ||
		benchmarkIdentity(actual) != j.id || text(actual, "data", "record") != string(expected) ||
		text(actual, "metadata", "annotations", openBaoCopyFenceOwner) != j.receipt.Run+":"+j.receipt.Source {
		return nil, errOpenBaoProviderStorage
	}
	return actual, sourceCurrent(ctx, j.client.run, j.source)
}

func (j *openBaoStageRetirementJournal) begin(ctx context.Context) error {
	if j.id != (benchmarkResource{}) {
		return errOpenBaoProviderStorage
	}
	raw, err := json.Marshal(j.receipt)
	if err != nil {
		return err
	}
	cm, err := j.client.create(ctx, j.source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": j.name, "namespace": openBaoPairJournalNamespace,
			"annotations": object{openBaoCopyFenceOwner: j.receipt.Run + ":" + j.receipt.Source}},
		"data": object{"record": string(raw)},
	})
	if err != nil {
		return err
	}
	j.id = benchmarkIdentity(cm)
	_, err = j.current(ctx)
	return err
}

func (j *openBaoStageRetirementJournal) advance(ctx context.Context, next openBaoStageRetirementReceipt) error {
	actual, err := j.current(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := j.client.patch(ctx, "configmap", openBaoPairJournalNamespace, actual,
		object{"op": "test", "path": "/data/record", "value": text(actual, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)}); err != nil {
		return err
	}
	j.receipt = next
	_, err = j.current(ctx)
	return err
}
