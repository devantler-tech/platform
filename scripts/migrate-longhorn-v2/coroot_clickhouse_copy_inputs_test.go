package main

import "testing"

func TestClickHouseCopyRequiresTheOnlyConsumerToBeTheRecordedPod(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	member := record.Stage.Before.Members[record.Stage.Ordinal]
	path, err := record.copyAssets()
	if err != nil {
		t.Fatal(err)
	}
	copyPod := clickHouseTestAPICreate(t, path.Pod, "52a37aac-4ad0-4184-95d2-083ac48e8465")
	valueObject(copyPod, "spec")["nodeName"] = member.Node
	record.CopyPod = benchmarkIdentity(copyPod)
	if !corootClickHouseCopyIsSoleConsumer([]object{copyPod}, record, member.Node) {
		t.Fatal("the recorded copy Pod may mount both claims on the selected node")
	}
	other := clickHouseTestAPICreate(t, path.Pod, "2c31be1d-165b-46c9-872c-e6eb79e322b6")
	valueObject(other, "metadata")["name"] = "unexpected-reader"
	valueObject(other, "spec")["volumes"] = []any{
		object{"name": "target", "persistentVolumeClaim": object{"claimName": record.Rebind.StagedClaim.Name}},
	}
	if corootClickHouseCopyIsSoleConsumer([]object{copyPod, other}, record, member.Node) ||
		corootClickHouseCopyIsSoleConsumer([]object{copyPod}, record, "another-node") {
		t.Fatal("a foreign consumer or a binding on another node must stop the copy")
	}
	valueObject(other, "metadata")["name"] = member.Pod.Name
	delete(valueObject(other, "spec"), "volumes")
	if corootClickHouseCopyIsSoleConsumer([]object{copyPod, other}, record, member.Node) {
		t.Fatal("the original member must be absent even if its volume declaration changed")
	}
}
