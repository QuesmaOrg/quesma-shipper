// Command quesma-release-sign is the release pipeline's ML-DSA-87 signer for release.json, and the
// key ceremony's generator. It writes only to stdout, so a seed never lands in a file it chose.
package main

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/QuesmaOrg/quesma-shipper/packaging/common"
)

const seedEnv = "RELEASE_MLDSA87_SEED_B64"

const usage = `usage: quesma-release-sign <command>
  keygen      print a new base64 ML-DSA-87 seed
  pubkey      print the public key line for $` + seedEnv + `
  pin DIR     print DIR/release.json with the SHA-256 of every target in DIR added
  sign        print the signature of release.json read from stdin, using $` + seedEnv + `
  verify KEYS SIG
              fail unless a key in the file KEYS signed release.json read from stdin with SIG`

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "quesma-release-sign:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch cmd := args[0]; {
	case cmd == "keygen" && len(args) == 1:
		seed := make([]byte, 32)
		rand.Read(seed)
		_, err := fmt.Fprintln(stdout, base64.StdEncoding.EncodeToString(seed))
		return err
	case cmd == "pubkey" && len(args) == 1:
		signer, err := signerFromEnv()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, common.EncodeReleaseKey(signer.PublicKey()))
		return err
	case cmd == "pin" && len(args) == 2:
		dir := args[1]
		manifest, err := os.ReadFile(filepath.Join(dir, common.ReleaseManifestTarget))
		if err != nil {
			return err
		}
		pinned, err := common.PinTargets(manifest, func(target string) (string, error) {
			return fileSHA256(filepath.Join(dir, target))
		})
		if err != nil {
			return err
		}
		_, err = stdout.Write(pinned)
		return err
	case cmd == "sign" && len(args) == 1:
		signer, err := signerFromEnv()
		if err != nil {
			return err
		}
		keys, err := common.ReleaseKeys()
		if err != nil {
			return err
		}
		if err := common.CheckSignerTrusted(keys, signer); err != nil {
			return err
		}
		manifest, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		signature, err := common.SignRelease(signer, manifest)
		if err != nil {
			return err
		}
		if err := common.VerifyRelease(keys, manifest, signature); err != nil {
			return err
		}
		_, err = stdout.Write(signature)
		return err
	case cmd == "verify" && len(args) == 3:
		text, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		keys, err := common.ParseReleaseKeys(text)
		if err != nil {
			return fmt.Errorf("%s: %w", args[1], err)
		}
		signature, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		manifest, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		if err := common.VerifyRelease(keys, manifest, signature); err != nil {
			return fmt.Errorf("keys in %s: %w", args[1], err)
		}
		return nil
	}
	return errors.New(usage)
}

func signerFromEnv() (*mldsa.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(os.Getenv(seedEnv))
	if err != nil || len(seed) == 0 {
		return nil, fmt.Errorf("%s must hold a base64 ML-DSA-87 seed", seedEnv)
	}
	return common.NewReleaseSigner(seed)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
