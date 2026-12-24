def archive_contract:
  {
    databaseUID: .cluster.metadata.uid,
    storeUID: .store.metadata.uid,
    plugins: .cluster.spec.plugins,
    configuration: (.store.spec.configuration | {endpointURL, destinationPath, s3Credentials})
  };

def has_uid:
  .metadata.deletionTimestamp == null and (.metadata.uid | strings | length > 0);

($before | length) == 1 and ($cluster | length) == 1 and ($store | length) == 1 and
($cluster[0] | has_uid) and ($store[0] | has_uid) and
(({cluster: $cluster[0], store: $store[0]} | archive_contract) == ($before[0] | archive_contract))
