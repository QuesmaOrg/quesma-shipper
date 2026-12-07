"""Generate operational keys and bootstrap the offline-signed ML-DSA trust root."""

import argparse
import os
from datetime import datetime, timedelta, timezone
from pathlib import Path

from cryptography.hazmat.primitives.serialization import load_pem_public_key
from securesystemslib.signer import CryptoSigner, SSlibKey
from tuf.api.metadata import Metadata, Root

ONLINE_ROLES = ("targets", "snapshot", "timestamp")
SCHEME = "ml-dsa-65/1"


def online(directory):
    directory.mkdir(mode=0o700)
    public = directory / "public"
    public.mkdir()
    for role in ONLINE_ROLES:
        signer = CryptoSigner.generate_mldsa(scheme=SCHEME)
        (directory / f"{role}.pem").write_bytes(signer.private_bytes)
        (public / f"{role}.pub").write_text(signer.public_key.keyval["public"])


def root(public, directory, version):
    if version < 1:
        raise ValueError("root version must be positive")
    payload = Root(version=version, expires=datetime.now(timezone.utc) + timedelta(days=365))
    for role in ONLINE_ROLES:
        key = SSlibKey.from_crypto(load_pem_public_key((public / f"{role}.pub").read_bytes()))
        if key.scheme != SCHEME or key.keyid in payload.keys:
            raise ValueError(f"{role} requires a distinct {SCHEME} public key")
        payload.add_key(key, role)

    directory.mkdir(mode=0o700)
    signer = CryptoSigner.generate_mldsa(scheme=SCHEME)
    (directory / "root.pem").write_bytes(signer.private_bytes)
    payload.add_key(signer.public_key, "root")
    signed = Metadata(payload)
    signed.sign(signer)
    payload.verify_delegate("root", signed.signed_bytes, signed.signatures)
    (directory / "pqc.root.json").write_bytes(signed.to_bytes())


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    operational = commands.add_parser("online", help="generate three online signers in a new directory")
    operational.add_argument("directory", type=Path)
    offline = commands.add_parser("root", help="generate the initial root on an offline machine")
    offline.add_argument("public", type=Path)
    offline.add_argument("directory", type=Path)
    offline.add_argument("--version", type=int, required=True)
    args = parser.parse_args()
    if args.command == "online":
        online(args.directory)
    else:
        root(args.public, args.directory, args.version)
