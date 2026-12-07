"""Publish temporary TUF repositories for the Go staging test; all private keys stay in memory."""

import json
import shutil
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

from securesystemslib.signer import CryptoSigner
from tuf.api.metadata import DelegatedRole, Delegations, MetaFile, Metadata, Root, Snapshot, TargetFile, Targets, Timestamp


def publish(directory, platform, signers, old_root, rsa, fault_role=None, fault=None, *, first_version=3):
    expires = datetime.now(timezone.utc) + timedelta(days=1)
    metadata_dir = directory / "metadata"
    target_dir = directory / "targets"
    metadata_dir.mkdir(parents=True)
    target_dir.mkdir()

    def write(name, payload, *keys):
        md = Metadata(payload)
        for key in keys:
            md.sign(key, append=True)
        if payload.type == fault_role and name != f"{first_version}.root.json" and fault != "allow-rsa":
            if fault == "rsa-only":
                md.sign(rsa)
            elif fault == "missing":
                md.signatures.clear()
            elif fault == "invalid":
                for sig in md.signatures.values():
                    sig.signature = "00" * (len(sig.signature) // 2)
            elif fault == "without-previous":
                del md.signatures[old_root.public_key.keyid]
            elif fault == "without-incoming":
                del md.signatures[signers["root"].public_key.keyid]
            else:
                raise ValueError(f"unknown signature fault {fault}")
        raw = md.to_bytes()
        (metadata_dir / name).write_bytes(raw)
        return MetaFile.from_data(payload.version, raw, ["sha256"])

    for version, root_key in [(first_version, old_root), (first_version + 1, signers["root"])]:
        root = Root(version=version, expires=expires)
        for role, key in signers.items():
            root.add_key((root_key if role == "root" else key).public_key, role)
        if version != first_version and fault == "allow-rsa":
            root.add_key(rsa.public_key, fault_role)
        keys = [old_root, root_key] if version != first_version else [old_root]
        write(f"{version}.root.json", root, *keys)

    binary = "quesma-shipper-" + platform.replace("/", "-")
    if platform.startswith("windows/"):
        binary += ".exe"
    release = {"version": "1.0.1", "published_at": "2026-01-01T00:00:00Z", "targets": {platform: binary}}
    files = {"release.json": json.dumps(release).encode(), binary: b"staging platform artifact"}
    targets = Targets(version=first_version, expires=expires)
    for name, data in files.items():
        target = TargetFile.from_data(name, data, ["sha256"])
        targets.targets[name] = target
        (target_dir / f"{target.hashes['sha256']}.{name}").write_bytes(data)

    snapshot_files = {}
    if fault in ("delegated-manifest", "delegated-artifact"):
        name = "release.json" if fault == "delegated-manifest" else binary
        del targets.targets[name]
        key = rsa.public_key
        role = DelegatedRole("packages", [key.keyid], 1, terminating=True, paths=[name])
        targets.delegations = Delegations({key.keyid: key}, roles={role.name: role})
        # A request for this child would fail with HTTP 404, distinct from a top-level lookup miss.
        snapshot_files["packages.json"] = MetaFile(version=1)

    # Hash each final child so even the negative cases reach signature verification.
    snapshot_files["targets.json"] = write(f"{first_version}.targets.json", targets, signers["targets"])
    snapshot = Snapshot(version=first_version, expires=expires, meta=snapshot_files)
    snapshot_meta = write(f"{first_version}.snapshot.json", snapshot, signers["snapshot"])
    write("timestamp.json", Timestamp(version=first_version, expires=expires, snapshot_meta=snapshot_meta), signers["timestamp"])


def main():
    directory, platform = Path(sys.argv[1]), sys.argv[2]
    roles = ("root", "targets", "snapshot", "timestamp")
    rsa = CryptoSigner.generate_rsa(size=2048)
    keys = {role: CryptoSigner.generate_mldsa(scheme="ml-dsa-65/1") for role in roles}
    old_root = CryptoSigner.generate_mldsa(scheme="ml-dsa-65/1")
    publish(directory / "mldsa", platform, keys, old_root, rsa)
    for role in roles:
        for fault in ("missing", "invalid", "rsa-only", "allow-rsa"):
            publish(directory / f"{role}-{fault}", platform, keys, old_root, rsa, role, fault)
    for fault in ("without-previous", "without-incoming"):
        publish(directory / f"root-{fault}", platform, keys, old_root, rsa, "root", fault)

    for fault in ("delegated-manifest", "delegated-artifact"):
        publish(directory / fault, platform, keys, old_root, rsa, fault=fault)

    # Existing releases trust one offline RSA key and one online key shared by all three roles.
    legacy = dict.fromkeys(roles, rsa)
    legacy["root"] = CryptoSigner.generate_rsa(size=2048)
    publish(directory / "legacy-rsa", platform, legacy, CryptoSigner.generate_rsa(size=2048), rsa, first_version=1)
    # The in-place cutover preserves previously published versioned metadata.
    for path in (directory / "legacy-rsa" / "metadata").glob("[0-9]*.json"):
        shutil.copyfile(path, directory / "mldsa" / "metadata" / path.name)

    # Compile each updater with its repository's public anchor, exactly as for a release build.
    roots = Path(__file__).resolve().parents[2] / "roots"
    for channel, embedded, repo, root in [
        ("legacy", "1.root.json", "legacy-rsa", "1.root.json"),
        ("pqc", "pqc.root.json", "mldsa", "3.root.json"),
    ]:
        generated = directory / repo / "metadata" / root
        overlay = {"Replace": {str(roots / embedded): str(generated.resolve())}}
        (directory / f"{channel}.overlay.json").write_text(json.dumps(overlay))


if __name__ == "__main__":
    main()
