"""Exercise the production publisher locally with disposable signers and a real RSA predecessor."""

import json
import os
import shutil
import sys
import tempfile
import unittest
from argparse import Namespace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

from securesystemslib.signer import CryptoSigner
from tuf.api.exceptions import LengthOrHashMismatchError, UnsignedMetadataError
from tuf.api.metadata import MetaFile, Metadata, Root, Snapshot, TargetFile, Targets, Timestamp

import publish

OLD = "1.0.0-1.111111111111"
NEW = "1.0.1-2.222222222222"


def signed(payload, signer):
    metadata = Metadata(payload)
    metadata.sign(signer)
    return metadata.to_bytes()


def new_root(version, signers, expires):
    root = Root(version=version, expires=expires)
    for role, signer in signers.items():
        root.add_key(signer.public_key, role)
    return signed(root, signers["root"])


def fixture(directory, platform):
    now = datetime.now(timezone.utc)
    expires = now + timedelta(days=7)
    current = directory / "repo/metadata"
    current.mkdir(parents=True)
    rsa = CryptoSigner.generate_rsa(size=2048)
    legacy = current / "1.root.json"
    legacy.write_bytes(new_root(1, dict.fromkeys(("root", *publish.ONLINE_ROLES), rsa), expires))
    old_manifest = directory / "previous.json"
    old_manifest.write_text(json.dumps({"version": OLD}))
    old_target = TargetFile.from_file("release.json", str(old_manifest), ["sha256"])
    targets = Targets(version=1, expires=expires, targets={"release.json": old_target})
    def store(role, payload):
        raw = signed(payload, rsa)
        (current / f"1.{role}.json").write_bytes(raw)
        return MetaFile.from_data(1, raw, ["sha256"])
    ref = store("targets", targets)
    snap = store("snapshot", Snapshot(version=1, expires=expires, meta={"targets.json": ref}))
    (current / "timestamp.json").write_bytes(signed(Timestamp(version=1, expires=expires, snapshot_meta=snap), rsa))
    signers = {role: CryptoSigner.generate_mldsa(scheme=publish.SCHEME) for role in ("root", *publish.ONLINE_ROLES)}
    root_file = directory / "pqc.root.json"
    root_file.write_bytes(new_root(2, signers, now + timedelta(days=365)))
    secrets = {f"TUF_MLDSA_{role.upper()}_PEM": signers[role].private_bytes.decode() for role in publish.ONLINE_ROLES}
    artifacts = directory / "artifacts"
    artifacts.mkdir()
    target = "quesma-shipper-" + platform.replace("/", "-") + (".exe" if platform.startswith("windows") else "")
    (artifacts / target).write_bytes(b"publisher staging artifact")
    (artifacts / "release.json").write_text(json.dumps({
        "version": NEW, "published_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"), "targets": {platform: target}}))
    return Namespace(root=root_file, legacy_root=legacy, current=current, artifacts=artifacts, output=directory / "new",
                     old_manifest=old_manifest, release=NEW, plan=False, recover_expired=False), secrets, now


def deploy(args):
    shutil.copytree(args.output, args.current.parent, dirs_exist_ok=True)
    shutil.rmtree(args.output)


class Publisher(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.args, secrets, self.now = fixture(Path(tmp.name), "linux/amd64")
        env = patch.dict(os.environ, secrets)
        env.start()
        self.addCleanup(env.stop)

    def test_release_refresh_and_recovery(self):
        args = self.args
        publish.run(args, self.now)
        version = Metadata.from_file(str(args.output / "metadata/timestamp.json")).signed.version
        deploy(args)
        args.release = ""
        with patch.dict(os.environ, {"TUF_MLDSA_TARGETS_PEM": ""}):
            publish.run(args, self.now)
        files = args.output / "metadata"
        timestamp = Metadata.from_file(str(files / "timestamp.json"))
        self.assertGreater(timestamp.signed.version, version)
        self.assertFalse(list(files.glob("*.targets.json")))
        deploy(args)
        late = self.now + timedelta(days=88)
        with self.assertRaisesRegex(ValueError, "expired metadata"):
            publish.run(args, late)
        args.recover_expired = True
        publish.run(args, late)
        renewed, = (args.output / "metadata").glob("*.targets.json")
        self.assertGreater(Metadata.from_file(str(renewed)).signed.expires, late + timedelta(days=89))

    def test_refresh_cannot_bootstrap(self):
        self.args.release = ""
        with self.assertRaisesRegex(ValueError, "full release"):
            publish.run(self.args, self.now)

    def test_wrong_role_key(self):
        with patch.dict(os.environ, {"TUF_MLDSA_TARGETS_PEM": os.environ["TUF_MLDSA_TIMESTAMP_PEM"]}):
            with self.assertRaises(UnsignedMetadataError):
                publish.run(self.args, self.now)
        self.assertFalse((self.args.output / "metadata/timestamp.json").exists())

    def test_tampered_snapshot_is_rejected(self):
        path = self.args.current / "1.snapshot.json"
        path.write_bytes(path.read_bytes() + b" ")
        with self.assertRaises(LengthOrHashMismatchError):
            publish.run(self.args, self.now)

    def test_paused_upload_resumes_above_reserved_versions(self):
        args = self.args
        publish.run(args, self.now)
        new = args.output / "metadata"
        timestamp = Metadata.from_file(str(new / "timestamp.json")).signed.version
        for path in new.glob("[0-9]*.json"):
            shutil.copyfile(path, args.current / path.name)
        shutil.rmtree(args.output)
        publish.run(args, self.now)
        retried = Metadata.from_file(str(args.output / "metadata/timestamp.json"))
        self.assertGreater(retried.signed.version, timestamp)

    def test_stale_release(self):
        self.args.release = "1.0.0-1.000000000000"
        with self.assertRaisesRegex(ValueError, "refusing to supersede"):
            publish.run(self.args, self.now)


def make_staging(directory, platform):
    args, secrets, now = fixture(directory, platform)
    with patch.dict(os.environ, secrets):
        publish.run(args, now)
        deploy(args)
        args.release = ""
        os.environ.pop("TUF_MLDSA_TARGETS_PEM")
        publish.run(args, now)
        deploy(args)
    overlay = {"Replace": {str(publish.ROOTS / "pqc.root.json"): str(args.root)}}
    (directory / "overlay.json").write_text(json.dumps(overlay))


if __name__ == "__main__":
    if len(sys.argv) == 3:
        make_staging(Path(sys.argv[1]), sys.argv[2])
    else:
        unittest.main()
