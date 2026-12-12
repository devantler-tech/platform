package main

func cnpgProofRetirementFences(record cnpgProofRecord) ([]object, error) {
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil {
		return nil, errCNPGProofRetirementStorage
	}
	receipts := record.RestoreReceipt
	return retainedCSIReclaimFences("lh-cnpg-proof-reclaim", record.Run, retainedCSIReferences{
		pv: receipts.PV, claim: receipts.Claim, backend: receipts.Volume, class: "longhorn-v2",
	}), nil
}
