def archive_matches($pattern): type=="string" and test($pattern);
def archive_bucket: archive_matches("\\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\\z");
def archive_owner: archive_matches("\\A[0-9]{12}\\z");
def archive_region: archive_matches("\\A[a-z]{2}-[a-z0-9-]+-[0-9]+\\z");
def archive_role: archive_matches("\\Aarn:aws:iam::[0-9]{12}:role/[A-Za-z0-9_+=,.@/-]+\\z");
def archive_digest: archive_matches("\\A[a-f0-9]{64}\\z");
def archive_bytes: type=="number" and .==floor and .>0 and .<=5497558138880;
def archive_version:
  type=="string" and (utf8bytelength>=1 and utf8bytelength<=1024) and .!="null" and
    (explode | all(.>=32 and .!=127));

# Authenticate the manifest, its signature and the catalogue before using this list.
def archive_payloads($manifest; $catalog):
  [
    ["candidate/capsule.kms",$manifest.package.sha256,8192],
    ["candidate/openbao.snap",$manifest.snapshot.sha256,5497558138880],
    ["candidate/openbao-lock.age",$manifest.lock.sha256,1048576],
    ["candidate/openbao-lock-list.json",$manifest.lock.inventory_sha256,10485760],
    ["candidate/mail-backup.json",$manifest.mail.backup_sha256,2097152],
    ["candidate/mail-volume.json",$manifest.mail.receipt_sha256,2097152],
    ["candidate/kopia-repository.tar",$manifest.mail.archive_sha256,5497558138880],
    ["media/platform-source.tar",$catalog.source_bundle_sha256,5497558138880]
  ] + ($catalog.artifacts | map(.sha256) | unique |
    map(["media/blobs/sha256/"+.,.,5497558138880]));
