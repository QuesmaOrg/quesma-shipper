# Generate the ML-DSA release keys

Run these commands from the publisher checkout (`gh pr checkout 202` while the PR is open).
The ceremony uses Bash, OpenSSL with ML-DSA support, jq and xxd. On macOS, if
`openssl list -signature-algorithms` does not list ML-DSA-65, use Homebrew’s
OpenSSL (`brew install openssl@3 jq`, then `export PATH="$(brew --prefix openssl@3)/bin:$PATH"`).

## Generate the three online keys

Use a trusted workstation and encrypted storage outside the checkout. The script creates
a fresh output directory and refuses to overwrite an existing one.

```sh
umask 077
work="$HOME/quesma-tuf-ceremony"
mkdir -p "$work"
bash scripts/tuf/keys.sh online "$work/online"
```

Already generated keys with the standalone shell helper? Its PEM files and signed public
root work with this release. Continue from the first step you have left.

## Sign the public root

Confirm the next unused root version in R2 before disconnecting. Use version 2 if the
latest published root is 1. Disconnect the same laptop, mount your encrypted drive,
and substitute its real name below. On a dedicated offline machine, bring the script,
its tools and the three files from `online/public/`.

```sh
offline="/Volumes/YOUR-ENCRYPTED-DRIVE/quesma-root"
bash scripts/tuf/keys.sh root "$work/online/public" "$offline" 2
cp "$offline/pqc.root.json" "$work/pqc.root.json"
```

Keep `root.pem` and its encrypted backup offline. Eject the drive before reconnecting.
The root expires after one year. Keep the key for renewal and for authorizing replacement
release keys. This command creates the initial trust anchor. A later rotation requires
the outgoing and incoming root signature thresholds.

## Configure GitHub and commit the public file

Set the raw PEM contents as secrets in the release environment. The subshell stops on
the first failed upload so you can retry it with the same keys.

```sh
(
  set -e
  for role in targets snapshot timestamp; do
    name=$(printf '%s' "$role" | tr '[:lower:]' '[:upper:]')
    gh secret set "TUF_MLDSA_${name}_PEM" --repo QuesmaOrg/quesma-shipper \
      --env tuf-publishing-testing < "$work/online/$role.pem"
  done
)
```

Copy the signed public JSON into the publisher checkout and verify it with the shipper.

```sh
cp "$work/pqc.root.json" src/packaging/common/roots/pqc.root.json
(cd src && go test -tags=tufpqc -run '^TestMLDSATrustAnchor$' ./packaging/common)
git add -- src/packaging/common/roots/pqc.root.json
```

Commit that public file to the publisher PR. It is the only ceremony output that goes into Git.
