# ML-DSA release keys

Use Python 3.10+ and the publisher branch. The initial policy uses ML-DSA-65, a separate key for each role, threshold one per role, and a one-year root. The key tool creates new directories, with private PEM files readable only by their owner. Use encrypted storage for those directories and the offline root backup.

## On the trusted release workstation

From the repository root, prepare the pinned wheels and a virtual environment. Pick a fresh work directory outside the checkout.

```sh
umask 077
work="$HOME/quesma-tuf-ceremony"
mkdir -m 700 "$work"
python3 -m venv "$work/venv"
py="$work/venv/bin/python"
lock=src/packaging/common/testdata/mldsa/requirements.txt
"$py" -m pip download --only-binary=:all: --require-hashes -r "$lock" -d "$work/wheels"
"$py" -m pip install --no-index --find-links "$work/wheels" --only-binary=:all: --require-hashes -r "$lock"
"$py" scripts/tuf/keys.py online "$work/online"
```

Upload the three PEM files directly to the GitHub environment used for release signing. The secret values are the raw PEM contents. Each command reads the file on standard input.

```sh
for role in targets snapshot timestamp; do
  name=$(printf '%s' "$role" | tr '[:lower:]' '[:upper:]')
  gh secret set "TUF_MLDSA_${name}_PEM" --repo QuesmaOrg/quesma-shipper \
    --env tuf-publishing-testing < "$work/online/$role.pem" || break
done
```

## On the offline root machine

Transfer the reviewed checkout, the hashed wheel set for the offline machine's OS, architecture and Python version, and **only the three public files** from `online/public/`. Use the same platform as the release workstation to reuse its wheel set. From the offline checkout, run the following, substituting the paths to the transferred files and an encrypted offline storage directory.

```sh
umask 077
python3 -m venv /path/to/offline-venv
py=/path/to/offline-venv/bin/python
"$py" -m pip install --no-index --find-links /path/to/wheels --only-binary=:all: --require-hashes \
  -r src/packaging/common/testdata/mldsa/requirements.txt
"$py" scripts/tuf/keys.py root /path/to/public /path/to/new-offline-key-directory --version 2
```

Version 2 assumes the latest published root is 1. Confirm the latest numbered root in R2 before signing. Keep `root.pem` and its backup offline. Transfer the signed public `pqc.root.json` back to the workstation, place it at `src/packaging/common/roots/pqc.root.json`, and commit that single file to the publisher PR. Check it with `(cd src && go test -tags=tufpqc -run '^TestMLDSATrustAnchor$' ./packaging/common)`. The root command bootstraps the initial trust anchor. Future root rotations require both the outgoing and incoming signature thresholds.
