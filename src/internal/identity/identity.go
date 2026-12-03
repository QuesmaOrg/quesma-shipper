// Package identity owns the install's identity unit and the naming rules derived from it. The
// install_id, age identity and name_key persist together as ONE file or not at all: losing one
// while keeping the others is worse than losing all three. String and Format redact the secrets.
package identity

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"

	"filippo.io/age"

	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

// IdentitySchema versions the on-disk unit. An unknown value means downgrade or corruption:
// refuse it rather than guess.
const IdentitySchema = 1

// FileName is the unit's file name inside the state directory.
const FileName = "identity.json"

// Unit is the install's identity, a value type so callers pass it rather than reach for globals.
type Unit struct {
	// InstallID is the machine pseudonym and the unit of erasure: one prefix sweep deletes a device.
	InstallID uuid.UUID

	// Identity is the age identity, the user-held default recipient in a standalone install. An
	// enterprise deployment adds org recipients and may withhold this one.
	Identity age.Identity

	// NameKey keys the mirror-name HMAC, blinding object names rather than merely hashing them: a
	// plaintext hash in a listable key is a confirmation oracle for anyone who can list the bucket.
	NameKey []byte

	// CreatedAt is when the unit was minted, UTC.
	CreatedAt time.Time
}

// unitFile is the on-disk shape, kept separate so the file format is explicit.
type unitFile struct {
	IdentitySchema int    `json:"identity_schema"`
	InstallID      string `json:"install_id"`
	AgeIdentity    string `json:"age_identity"`
	AgeRecipient   string `json:"age_recipient"`
	NameKey        string `json:"name_key"`
	CreatedAt      string `json:"created_at"`
}

// Recipient returns the public recipient for this install's own identity.
func (u *Unit) Recipient() age.Recipient {
	rec, err := recipientOf(u.Identity)
	if err != nil {
		panic(err)
	}
	return rec
}

func recipientOf(id age.Identity) (age.Recipient, error) {
	switch id := id.(type) {
	case *age.X25519Identity:
		return id.Recipient(), nil
	case *age.HybridIdentity:
		return id.Recipient(), nil
	default:
		return nil, fmt.Errorf("unsupported age identity type %T", id)
	}
}

// String redacts: the likeliest way a private key escapes is an incidental log line.
func (u Unit) String() string {
	return fmt.Sprintf("identity.Unit{install_id:%s, age_recipient:%s, name_key:REDACTED, age_identity:REDACTED}",
		u.InstallID, fmt.Sprint(u.Recipient()))
}

// Format routes every verb through String, so %v, %s and %#v all redact.
func (u Unit) Format(f fmt.State, verb rune) {
	fmt.Fprint(f, u.String())
}

// Mint generates a new identity unit and writes it to stateDir, refusing to overwrite an existing
// one: that would orphan every object the previous unit named and every archive it could decrypt.
func Mint(stateDir string) (*Unit, error) {
	if err := platform.EnsureDir(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}

	path := filepath.Join(stateDir, FileName)
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("identity: %s already exists: refusing to mint over an existing unit", path)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("identity: stat %s: %w", path, err)
	}

	id, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, fmt.Errorf("identity: generate age identity: %w", err)
	}
	nameKey := make([]byte, formats.NameKeySize)
	if _, err := rand.Read(nameKey); err != nil {
		return nil, fmt.Errorf("identity: generate name_key: %w", err)
	}

	u := &Unit{
		InstallID: uuid.New(),
		Identity:  id,
		NameKey:   nameKey,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := save(path, u); err != nil {
		return nil, err
	}
	return u, nil
}

// maxUnitBytes bounds the read: a cap means a replaced file cannot be a memory attack.
const maxUnitBytes = 1 << 20

// Load reads the identity unit from stateDir.
func Load(stateDir string) (*Unit, error) {
	path := filepath.Join(stateDir, FileName)

	// One open, with the mode checked on the FILE that was opened: a symlink swapped in between a
	// stat and a read would let the mode of one file authorise reading another. It holds the
	// private age identity, so ReadPrivate's mode gate applies.
	raw, err := platform.ReadPrivate(path, maxUnitBytes)
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	var uf unitFile
	if err := json.Unmarshal(raw, &uf); err != nil {
		return nil, fmt.Errorf("identity: parse %s: %w", path, err)
	}
	if uf.IdentitySchema != IdentitySchema {
		return nil, fmt.Errorf("identity: %s has identity_schema %d, this client speaks %d: refusing to guess",
			path, uf.IdentitySchema, IdentitySchema)
	}

	installID, err := uuid.Parse(uf.InstallID)
	if err != nil {
		return nil, fmt.Errorf("identity: install_id: %w", err)
	}
	if strings.ContainsAny(uf.AgeIdentity, "\r\n") {
		return nil, errors.New("identity: age_identity must be a single line")
	}
	ids, err := age.ParseIdentities(strings.NewReader(uf.AgeIdentity + "\n"))
	if err != nil {
		return nil, fmt.Errorf("identity: age_identity: %w", err)
	}
	if len(ids) != 1 {
		return nil, errors.New("identity: age_identity must contain exactly one identity")
	}
	ageID := ids[0]
	rec, err := recipientOf(ageID)
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	nameKey, err := hex.DecodeString(uf.NameKey)
	if err != nil {
		return nil, fmt.Errorf("identity: name_key: %w", err)
	}
	if len(nameKey) != formats.NameKeySize {
		return nil, fmt.Errorf("identity: name_key is %d bytes, want %d", len(nameKey), formats.NameKeySize)
	}
	createdAt, err := time.Parse(time.RFC3339, uf.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("identity: created_at: %w", err)
	}
	// A stored recipient that disagrees means the file was edited, and the naming and encryption
	// halves may no longer belong together.
	if got := fmt.Sprint(rec); uf.AgeRecipient != "" && uf.AgeRecipient != got {
		return nil, fmt.Errorf("identity: age_recipient does not match age_identity")
	}

	return &Unit{
		InstallID: installID,
		Identity:  ageID,
		NameKey:   nameKey,
		CreatedAt: createdAt.UTC(),
	}, nil
}

// save writes through the one sanctioned write path, so a crash leaves either no unit or a
// complete one, never a half-written key.
func save(path string, u *Unit) error {
	uf := unitFile{
		IdentitySchema: IdentitySchema,
		InstallID:      u.InstallID.String(),
		AgeIdentity:    fmt.Sprint(u.Identity),
		AgeRecipient:   fmt.Sprint(u.Recipient()),
		NameKey:        hex.EncodeToString(u.NameKey),
		CreatedAt:      u.CreatedAt.Format(time.RFC3339),
	}
	if err := platform.WriteJSON(path, uf, 0o600); err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	return nil
}
