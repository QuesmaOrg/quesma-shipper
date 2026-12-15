#!/usr/bin/env bash
# Bootstrap the ML-DSA-65 trust root and its online signing keys.
set -euo pipefail
umask 077

usage() {
  printf '%s\n' 'Usage: bash scripts/tuf/keys.sh online NEW-DIR' \
    '       bash scripts/tuf/keys.sh root PUBLIC-DIR NEW-OFFLINE-DIR ROOT-VERSION' >&2
  exit 2
}

keypair() {
  openssl genpkey -provparam ml-dsa.output_formats=seed-only -algorithm ML-DSA-65 -out "$1"
  openssl pkey -in "$1" -pubout -out "$2"
}

# The only escaped characters in this fixed schema are newlines in normalized SPKI PEMs.
# OLPC canonical JSON serializes those as literal line feeds and has no terminal newline.
canonical() {
  jq -Scj . "$1" | jq -Rsj 'split("\\n") | join("\n")'
}

case "${1:-}" in
  online)
    [[ $# == 2 ]] || usage
    out=$2
    mkdir -m 700 "$out"
    mkdir "$out/public"
    for role in targets snapshot timestamp; do
      keypair "$out/$role.pem" "$out/public/$role.pub"
    done
    printf 'Online PEMs in %s, public keys in %s/public\n' "$out" "$out"
    ;;
  root)
    [[ $# == 4 && $4 =~ ^[1-9][0-9]{0,8}$ ]] || usage
    public=$2
    out=$3
    version=$4
    mkdir -m 700 "$out"
    scratch=$(mktemp -d)
    trap 'rm -rf -- "$scratch"' EXIT
    for role in targets snapshot timestamp; do
      pub="$scratch/$role.pub"
      openssl pkey -pubin -in "$public/$role.pub" -pubout -out "$pub"
      if ! openssl asn1parse -in "$pub" | grep -E 'OBJECT +:(ML-DSA-65|2[.]16[.]840[.]1[.]101[.]3[.]4[.]3[.]18)$' >/dev/null; then
        printf '%s must contain an ML-DSA-65 public key\n' "$public/$role.pub" >&2
        exit 1
      fi
    done
    keypair "$out/root.pem" "$scratch/root.pub"
    for role in root targets snapshot timestamp; do
      jq -n --rawfile pem "$scratch/$role.pub" \
        '{keytype:"ml-dsa",scheme:"ml-dsa-65/1",keyval:{public:$pem}}' > "$scratch/key.json"
      id=$(canonical "$scratch/key.json" | openssl dgst -sha256 -binary | xxd -p -c 64)
      jq -n --arg role "$role" --arg id "$id" --slurpfile key "$scratch/key.json" \
        '{role:$role,id:$id,key:$key[0]}' > "$scratch/$role.entry"
    done
    jq -se --argjson version "$version" '
      if (map(.id) | unique | length) != 4 then error("roles require distinct keys") else . end |
      { _type:"root", spec_version:"1.0.0", version:$version, consistent_snapshot:true,
        expires:(now + 365*86400 | todateiso8601),
        keys:(map({key:.id, value:.key}) | from_entries),
        roles:(map({key:.role, value:{keyids:[.id],threshold:1}}) | from_entries) }
    ' "$scratch"/*.entry > "$scratch/signed.json"

    { printf 'tuf\001'; canonical "$scratch/signed.json" | openssl dgst -sha512 -binary; } > "$scratch/message"
    openssl pkeyutl -sign -rawin -inkey "$out/root.pem" -in "$scratch/message" -out "$scratch/signature"
    openssl pkeyutl -verify -rawin -pubin -inkey "$scratch/root.pub" -in "$scratch/message" -sigfile "$scratch/signature"
    signature=$(xxd -p "$scratch/signature" | tr -d '\n')
    jq --arg sig "$signature" '{signatures:[{keyid:.roles.root.keyids[0],sig:$sig}],signed:.}' \
      "$scratch/signed.json" > "$out/pqc.root.json"
    printf 'Public trust anchor in %s/pqc.root.json. Back up %s/root.pem offline.\n' "$out" "$out"
    ;;
  *) usage ;;
esac
