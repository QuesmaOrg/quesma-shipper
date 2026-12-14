"""Publish a release or refresh verified top-level TUF metadata at the existing repository."""

import argparse
import json
import os
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path

from cryptography.hazmat.primitives.serialization import load_pem_private_key
from securesystemslib.signer import CryptoSigner
from tuf.api.metadata import MetaFile, Metadata, Snapshot, TargetFile, Targets, Timestamp

ONLINE_ROLES = ("targets", "snapshot", "timestamp")
SCHEME = "ml-dsa-65/1"

ROOTS = Path(__file__).resolve().parents[2] / "src/packaging/common/roots"
VERSION = re.compile(r"(\d+)\.(\d+)\.(\d+)-(\d+)\.([0-9a-f]{12,40})")
ARCHIVE = re.compile(r"(\d+)\.(root|targets|snapshot)\.json")


def verify(root, role, metadata):
    if metadata.signed.type != role:
        raise ValueError(f"expected {role}, got {metadata.signed.type}")
    root.verify_delegate(role, metadata.signed_bytes, metadata.signatures)


def read_child(directory, root, role, parent_ref):
    raw = (directory / f"{parent_ref.version}.{role}.json").read_bytes()
    parent_ref.verify_length_and_hashes(raw)
    metadata = Metadata.from_bytes(raw)
    verify(root, role, metadata)
    if metadata.signed.version != parent_ref.version:
        raise ValueError(f"inconsistent {role} version")
    return metadata


def inspect(directory, root_file, legacy_file, now, release, recover):
    anchor = Metadata.from_file(str(root_file))
    root = anchor.signed
    verify(root, "root", anchor)
    if root.is_expired(now) or not root.consistent_snapshot:
        raise ValueError("the ML-DSA root must be current and enable consistent snapshots")
    ids = set()
    for role in ("root", *ONLINE_ROLES):
        policy = root.roles[role]
        if policy.threshold != 1 or len(policy.keyids) != 1:
            raise ValueError(f"{role} requires one dedicated key")
        keyid = policy.keyids[0]
        if root.keys[keyid].scheme != SCHEME or keyid in ids:
            raise ValueError(f"{role} requires a distinct {SCHEME} key")
        ids.add(keyid)

    legacy = Metadata.from_file(str(legacy_file)).signed
    archives = [ARCHIVE.fullmatch(p.name) for p in directory.iterdir()]
    roots = {int(m[1]) for m in archives if m and m[2] == "root"}
    existing = directory / f"{root.version}.root.json"
    if root.version in roots and existing.read_bytes() != root_file.read_bytes():
        raise ValueError("a different root already occupies the requested version")
    if not roots or max(roots) > root.version or root.version > max(roots) + 1:
        raise ValueError("unexpected published root version")
    ts = Metadata.from_file(str(directory / "timestamp.json"))
    legacy_timestamp = set(ts.signatures) == set(legacy.roles["timestamp"].keyids)
    if legacy_timestamp:
        if not release or root.version != legacy.version + 1 or roots - {legacy.version, root.version}:
            raise ValueError("RSA cutover requires a full release and the next root version")
        published = Metadata.from_file(str(directory / f"{legacy.version}.root.json"))
        if published.signed != legacy:
            raise ValueError("published RSA root differs from its pinned copy")
        authority = legacy
    else:
        if not existing.exists():
            raise ValueError("the embedded ML-DSA root has not been published")
        authority = root
    verify(authority, "timestamp", ts)
    snap = read_child(directory, authority, "snapshot", ts.signed.snapshot_meta)
    targets_ref = snap.signed.meta["targets.json"]
    targets = read_child(directory, authority, "targets", targets_ref)
    # The first full cutover replaces every RSA target, even if the old channel has expired.
    if not legacy_timestamp and not recover and any(m.signed.is_expired(now) for m in (ts, snap, targets)):
        raise ValueError("expired metadata: run the explicit recovery workflow")
    if not legacy_timestamp and (set(snap.signed.meta) != {"targets.json"} or targets.signed.delegations is not None):
        raise ValueError("expected top-level targets only")
    latest = max([ts.signed.version, *(int(m[1]) for m in archives if m)])
    return root, targets.signed, targets_ref, max(int(now.timestamp()), latest + 1)


def release_order(value):
    match = VERSION.fullmatch(value)
    if not match:
        raise ValueError(f"invalid shipper release version {value!r}")
    return tuple(map(int, match.groups()[:4]))


def collect(artifacts, release, previous, old_manifest, output):
    old_data = old_manifest.read_bytes()
    previous.targets["release.json"].verify_length_and_hashes(old_data)
    current = json.loads(old_data)["version"]
    if release != current and release_order(release) <= release_order(current):
        raise ValueError(f"refusing to supersede {current} with {release}")
    manifest = json.loads((artifacts / "release.json").read_bytes())
    if manifest["version"] != release or not isinstance(manifest["targets"], dict) or not manifest["targets"]:
        raise ValueError("release manifest does not describe this build")
    result = {}
    for file in sorted(artifacts.iterdir()):
        if not file.is_file() or file.is_symlink() or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]*", file.name):
            raise ValueError(f"invalid artifact: {file.name}")
        target = TargetFile.from_file(file.name, str(file), ["sha256"])
        os.link(file, output / f"{target.hashes['sha256']}.{file.name}")
        result[file.name] = target
    if missing := set(manifest["targets"].values()) - result.keys():
        raise ValueError(f"missing release artifacts: {sorted(missing)}")
    if release == current and result != previous.targets:
        raise ValueError("different artifacts already published for this release")
    return result


def emit(root, output, payload):
    role = payload.type
    pem = os.environ[f"TUF_MLDSA_{role.upper()}_PEM"]
    signer = CryptoSigner(load_pem_private_key(pem.encode(), password=None))
    metadata = Metadata(payload)
    metadata.sign(signer)
    verify(root, role, metadata)
    raw = metadata.to_bytes()
    name = "timestamp.json" if role == "timestamp" else f"{payload.version}.{role}.json"
    (output / name).write_bytes(raw)
    return MetaFile.from_data(payload.version, raw, ["sha256"])


def run(args, now):
    root, targets, targets_ref, version = inspect(
        args.current, args.root, args.legacy_root, now, args.release, args.recover_expired)
    renew = bool(args.release) or targets.expires <= now + timedelta(days=30)
    if args.plan:
        print(f"needs_targets={'true' if renew else 'false'}")
        digest = targets.targets["release.json"].hashes["sha256"]
        if not re.fullmatch("[0-9a-f]{64}", digest):
            raise ValueError("invalid digest on published release manifest")
        print(f"manifest_object={digest}.release.json")
        return
    metadata = args.output / "metadata"
    metadata.mkdir(parents=True, exist_ok=False)
    if args.release:
        files = args.output / "targets"
        files.mkdir()
        entries = collect(args.artifacts, args.release, targets, args.old_manifest, files)
        targets = Targets(targets=entries)
    if renew:
        targets.version = version
        targets.expires = now + timedelta(days=90)
        targets_ref = emit(root, metadata, targets)
    expires = now + timedelta(days=7)
    snapshot = Snapshot(version=version, expires=expires, meta={"targets.json": targets_ref})
    snapshot_ref = emit(root, metadata, snapshot)
    emit(root, metadata, Timestamp(version=version, expires=expires, snapshot_meta=snapshot_ref))
    (metadata / f"{root.version}.root.json").write_bytes(args.root.read_bytes())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=ROOTS / "pqc.root.json")
    parser.add_argument("--legacy-root", type=Path, default=ROOTS / "1.root.json")
    parser.add_argument("--current", type=Path, required=True)
    parser.add_argument("--output", type=Path, default=Path(".tuf/new"))
    parser.add_argument("--artifacts", type=Path, default=Path("artifacts"))
    parser.add_argument("--old-manifest", type=Path, default=Path(".tuf/current-release.json"))
    parser.add_argument("--release", default=os.environ.get("RELEASE_VERSION", ""))
    parser.add_argument("--recover-expired", action="store_true", default=os.environ.get("RECOVER_EXPIRED") == "true")
    parser.add_argument("--plan", action="store_true")
    run(parser.parse_args(), datetime.now(timezone.utc))
