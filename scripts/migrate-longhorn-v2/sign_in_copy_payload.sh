#!/bin/sh
set -eu
umask 077
fail() {
  printf '%s\n' 'CODEX_SIGN_IN_COPY=REFUSED' >&2
  exit 1
}

test "$#" -eq 3 || fail
source_root=$1
target_root=$2
expected_generation=$3
source_dir="$source_root/codex"
target_dir="$target_root/codex"
test -d "$source_dir" && test ! -L "$source_root" && test ! -L "$source_dir" || fail
test -d "$target_root" && test ! -L "$target_root" && test ! -L "$target_dir" || fail
test "$(stat -c %d "$source_dir")" != "$(stat -c %d "$target_root")" || fail
awk -v mount="$source_root" '
  $5==mount {
    count++
    if ($6 ~ /(^|,)ro(,|$)/) read_only++
  }
  END { exit !(count==1 && read_only==1) }
' /proc/self/mountinfo || fail
for file in auth.json sign-in-generation; do
  source_file="$source_dir/$file"
  test -f "$source_file" && test ! -L "$source_file" && test -s "$source_file" || fail
  test "$(stat -c %s "$source_file")" -le 1048576 || fail
done
test "$(stat -c %s "$source_dir/sign-in-generation")" -le 128 || fail
test "$(cat "$source_dir/sign-in-generation")" = "$expected_generation" || fail
jq -e '
  .auth_mode=="chatgpt" and .OPENAI_API_KEY==null and
  (.tokens.refresh_token|type=="string" and length>0) and
  (.tokens.access_token|type=="string" and length>0)
' "$source_dir/auth.json" >/dev/null 2>&1 || fail

verify_target() {
  test -d "$target_dir" && test ! -L "$target_dir" &&
    test "$(find "$target_dir" -mindepth 1 -maxdepth 1 | wc -l)" -eq 2 || fail
  for file in auth.json sign-in-generation; do
    target_file="$target_dir/$file"
    test -f "$target_file" && test ! -L "$target_file" || fail
    test "$(stat -c %a "$target_file")" = 600 || fail
    cmp -s "$source_dir/$file" "$target_file" || fail
  done
}

if test -e "$target_dir"; then
  verify_target
  printf '%s\n' 'CODEX_SIGN_IN_COPY=VERIFIED files=2 writes=0'
  exit 0
fi

staging=$(mktemp -d "$target_root/.codex-copy.XXXXXXXX")
trap 'rm -rf -- "$staging"' EXIT
for file in auth.json sign-in-generation; do
  cp -- "$source_dir/$file" "$staging/$file"
  chmod 600 "$staging/$file"
done
mv -nT -- "$staging" "$target_dir"
verify_target
sync -f "$target_root"
printf '%s\n' 'CODEX_SIGN_IN_COPY=VERIFIED files=2 writes=1'
