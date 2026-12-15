#!/usr/bin/env bash
# The timestamp is the publication commit. Every object it references is immutable.
set -euo pipefail

uri=${R2_URI:?R2_URI must be the s3:// bucket or prefix}
[[ $uri == s3://* ]]
location=${uri#s3://}
bucket=${location%%/*}
prefix=${location#"$bucket"}
prefix=${prefix#/}
prefix=${prefix%/}
prefix=${prefix:+$prefix/}
[[ -n $bucket ]]

immutable() {
  local file=$1 key=$2
  shift 2
  if aws s3api put-object --bucket "$bucket" --key "$prefix$key" --body "$file" \
      --if-none-match '*' "$@" >/dev/null; then
    return
  fi
  # An interrupted publication may already have written this exact object.
  aws s3api get-object --bucket "$bucket" --key "$prefix$key" .tuf/existing >/dev/null
  cmp "$file" .tuf/existing
}

case "$1" in
  fetch)
    mkdir -p .tuf/metadata
    aws s3api get-object --bucket "$bucket" --key "${prefix}metadata/timestamp.json" \
      --query ETag --output text .tuf/metadata/timestamp.json > .tuf/timestamp.etag
    aws s3 sync "${uri%/}/metadata/" .tuf/metadata/ --exclude timestamp.json --only-show-errors
    ;;
  manifest)
    [[ $2 =~ ^[0-9a-f]{64}\.release\.json$ ]]
    aws s3api get-object --bucket "$bucket" --key "${prefix}targets/$2" .tuf/current-release.json >/dev/null
    ;;
  publish)
    shopt -s nullglob
    for target in .tuf/new/targets/*; do
      object=${target##*/}
      [[ $object =~ ^[0-9a-f]{64}\.[A-Za-z0-9._-]+$ ]]
      immutable "$target" "targets/$object" --content-disposition "attachment; filename=\"${object#*.}\""
    done
    for file in .tuf/new/metadata/[0-9]*.json; do
      name=${file##*/}
      if [[ -f .tuf/metadata/$name ]]; then
        cmp "$file" ".tuf/metadata/$name"
      else
        immutable "$file" "metadata/$name" --content-type application/json
      fi
    done
    aws s3api put-object --bucket "$bucket" --key "${prefix}metadata/timestamp.json" \
      --body .tuf/new/metadata/timestamp.json --if-match "$(cat .tuf/timestamp.etag)" \
      --cache-control no-cache --content-type application/json >/dev/null
    ;;
  *) exit 2 ;;
esac
