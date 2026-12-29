package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

type Manager struct {
	store ObjectStore
	org   string
	now   func() time.Time
	// transition is test-only fault injection; production leaves it nil.
	transition func(string) error
}

// Implemented by a provider that cannot version (R2): the one way past the versioning check.
type versionlessStore interface{ cannotVersion() bool }

func (m *Manager) cannotVersion() bool {
	store, ok := m.store.(versionlessStore)
	return ok && store.cannotVersion()
}

func NewManager(store ObjectStore) (*Manager, error) {
	if store == nil {
		return nil, errors.New("object store is required")
	}
	return &Manager{store: store, now: time.Now}, nil
}

func (m *Manager) ForOrganization(org string) (*Manager, error) {
	if !orgPattern.MatchString(org) {
		return nil, errors.New("organization must be a lowercase slug of at most 63 characters")
	}
	return &Manager{store: m.store, org: org, now: m.now, transition: m.transition}, nil
}

func enrollmentOrganization(token string) (string, error) {
	org, _, err := organizationToken(token)
	if err != nil {
		return "", ErrForbidden
	}
	return org, nil
}

func deviceOrganization(org string) (string, error) {
	if !orgPattern.MatchString(org) {
		return "", ErrUnknownInstall
	}
	return org, nil
}

func (m *Manager) time() time.Time { return m.now().UTC() }

func (m *Manager) after(name string) error {
	if m.transition != nil {
		return m.transition(name)
	}
	return nil
}

func getRecord[T any](ctx context.Context, store ObjectStore, key string) (T, string, error) {
	var out T
	raw, version, err := store.Get(ctx, key)
	if err != nil {
		return out, "", err
	}
	if err := strictDecode(raw, &out); err != nil {
		return out, "", fmt.Errorf("decode %s: %w", key, err)
	}
	return out, version, nil
}

func createRecord(ctx context.Context, store ObjectStore, key string, value any) error {
	raw, err := encodeRecord(value)
	if err != nil {
		return err
	}
	return store.Create(ctx, key, raw)
}

func replaceRecord(ctx context.Context, store ObjectStore, key, version string, value any) error {
	raw, err := encodeRecord(value)
	if err != nil {
		return err
	}
	return store.Replace(ctx, key, version, raw)
}

// collect loads n items at bounded concurrency and keeps the found ones in input order, never nil.
func collect[T any](n int, load func(i int) (T, bool)) []T {
	items := make([]T, n)
	found := make([]bool, n)
	var group errgroup.Group
	group.SetLimit(16)
	for i := range n {
		group.Go(func() error {
			items[i], found[i] = load(i)
			return nil
		})
	}
	_ = group.Wait()
	out := make([]T, 0, n)
	for i, ok := range found {
		if ok {
			out = append(out, items[i])
		}
	}
	return out
}

func (m *Manager) LoadConfig(ctx context.Context) (FleetConfig, string, error) {
	cfg, version, _, err := m.loadConfig(ctx)
	return cfg, version, err
}

func (m *Manager) loadConfig(ctx context.Context) (FleetConfig, string, []byte, error) {
	raw, version, err := m.store.Get(ctx, configKey(m.org))
	if err != nil {
		return FleetConfig{}, "", nil, err
	}
	var cfg FleetConfig
	if err := strictDecode(raw, &cfg); err != nil {
		return FleetConfig{}, "", nil, fmt.Errorf("decode config: %w", err)
	}
	collectionErr := normalizeCollectionMode(&cfg, false)
	if err := validateConfig(cfg); err != nil {
		return FleetConfig{}, "", nil, fmt.Errorf("stored config is invalid: %w", err)
	}
	if collectionErr != nil {
		cfg.Collection = nil
		cfg.CollectionError = "Stored collection requires correction: " + collectionErr.Error()
	}
	if cfg.Organization != m.org {
		return FleetConfig{}, "", nil, errors.New("stored config names another organization")
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName = cfg.Organization
	}
	return cfg, version, raw, nil
}

func (m *Manager) Init(ctx context.Context, cfg FleetConfig) error {
	cfg.Schema, cfg.Organization, cfg.UpdatedAt = schemaVersion, m.org, m.time()
	if cfg.DisplayName == "" {
		cfg.DisplayName = m.org
	}
	if err := normalizeCollection(&cfg); err != nil {
		return err
	}
	if err := validateConfigForWrite(cfg); err != nil {
		return err
	}
	if !m.cannotVersion() {
		enabled, err := m.store.VersioningEnabled(ctx)
		if err != nil {
			return fmt.Errorf("verify object versioning: %w", err)
		}
		if !enabled {
			return errors.New("object versioning is required")
		}
	}
	// Only an administrator creates an organization.
	raw, err := m.prepareConfigWrite(ctx, configAuthorAdministrator, cfg)
	if err != nil {
		return err
	}
	return m.store.Create(ctx, configKey(m.org), raw)
}

func (m *Manager) ApplyConfig(ctx context.Context, author configAuthor, cfg FleetConfig, expectedVersion string) error {
	cfg.Schema, cfg.Organization, cfg.UpdatedAt = schemaVersion, m.org, m.time()
	if err := normalizeCollection(&cfg); err != nil {
		return err
	}
	if err := validateConfigForWrite(cfg); err != nil {
		return err
	}
	raw, err := m.prepareConfigWrite(ctx, author, cfg)
	if err != nil {
		return err
	}
	return m.store.Replace(ctx, configKey(m.org), expectedVersion, raw)
}

func (m *Manager) CreateGrant(ctx context.Context, expires time.Time) (string, error) {
	prefix := "fmi2." + m.org + "."
	token, id, digest, err := mintToken(prefix)
	if err != nil {
		return "", err
	}
	now := m.time()
	if !expires.After(now) {
		return "", errors.New("expiry must be in the future")
	}
	rec := GrantRecord{Schema: schemaVersion, ID: id, SecretDigest: digest, ExpiresAt: expires.UTC(), CreatedAt: now}
	if err := createRecord(ctx, m.store, grantKey(m.org, id), rec); err != nil {
		return "", err
	}
	return token, nil
}

func (m *Manager) CreateInvite(ctx context.Context, expires time.Time) (string, error) {
	prefix := "fmi2." + m.org + "."
	token, id, digest, err := mintToken(prefix)
	if err != nil {
		return "", err
	}
	now := m.time()
	if !expires.After(now) {
		return "", errors.New("expiry must be in the future")
	}
	rec := InviteRecord{Schema: schemaVersion, ID: id, SecretDigest: digest, ExpiresAt: expires.UTC(), CreatedAt: now}
	if err := createRecord(ctx, m.store, inviteKey(m.org, id), rec); err != nil {
		return "", err
	}
	return token, nil
}

func uuidParse(value string) (string, error) {
	if !uploadUUIDRe.MatchString(value) {
		return "", errors.New("not UUID")
	}
	return strings.ToLower(value), nil
}

func enrollmentDigest(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (m *Manager) EnrollGrant(ctx context.Context, token string, in InstallRecord) error {
	canonicalID, err := uuidParse(in.InstallID)
	if err != nil {
		return errors.New("install id is not a UUID")
	}
	in.InstallID = canonicalID
	org, id, err := organizationToken(token)
	prefix := "fmi2." + m.org + "."
	if err != nil || org != m.org {
		return ErrForbidden
	}
	grant, _, err := getRecord[GrantRecord](ctx, m.store, grantKey(m.org, id))
	if errors.Is(err, ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if grant.Schema != schemaVersion || !verifyToken(token, prefix, grant.ID, grant.SecretDigest) ||
		grant.RevokedAt != nil || !m.time().Before(grant.ExpiresAt) {
		return ErrForbidden
	}
	in.Schema, in.Organization, in.Status = schemaVersion, m.org, InstallActive
	in.CreatedAt, in.UpdatedAt = m.time(), m.time()
	if err := createRecord(ctx, m.store, installKey(m.org, in.InstallID), in); errors.Is(err, ErrConflict) {
		current, _, readErr := getRecord[InstallRecord](ctx, m.store, installKey(m.org, in.InstallID))
		if readErr != nil {
			return readErr
		}
		if current.Status == InstallActive && sameEnrollmentIdentity(current, in) {
			return nil
		}
		return ErrEnrollmentConflict
	} else {
		return err
	}
}

// EnrollInvite is a four-write transaction whose durable intermediate states are recoverable.
// A reservation never times out: only an administrator or partner can prove it safe to release.
func (m *Manager) EnrollInvite(ctx context.Context, token string, in InstallRecord) error {
	canonicalID, err := uuidParse(in.InstallID)
	if err != nil {
		return errors.New("install id is not a UUID")
	}
	in.InstallID = canonicalID
	org, id, err := organizationToken(token)
	prefix := "fmi2." + m.org + "."
	if err != nil || org != m.org {
		return ErrForbidden
	}
	key := inviteKey(m.org, id)
	inv, version, err := getRecord[InviteRecord](ctx, m.store, key)
	if errors.Is(err, ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	now := m.time()
	if inv.Schema != schemaVersion || !verifyToken(token, prefix, inv.ID, inv.SecretDigest) || inv.RevokedAt != nil {
		return ErrForbidden
	}
	in.Schema, in.Organization = schemaVersion, m.org
	if inv.ReservedInstallID == "" && !now.Before(inv.ExpiresAt) {
		return ErrForbidden
	}
	if inv.SpentAt != nil && (inv.ReservedInstallID != in.InstallID || inv.ReservedEnrollmentDigest != in.EnrollmentDigest) {
		return ErrForbidden
	}
	if inv.ReservedInstallID == "" {
		inv.ReservedInstallID, inv.ReservedEnrollmentDigest = in.InstallID, in.EnrollmentDigest
		inv.ReservedAt = &now
		if err := replaceRecord(ctx, m.store, key, version, inv); err != nil {
			if errors.Is(err, ErrConflict) {
				return m.EnrollInvite(ctx, token, in)
			}
			return err
		}
		if err := m.after("reserved"); err != nil {
			return err
		}
	} else if inv.ReservedInstallID != in.InstallID || inv.ReservedEnrollmentDigest != in.EnrollmentDigest {
		return ErrForbidden
	}

	installObjectKey := installKey(m.org, in.InstallID)
	current, installVersion, getErr := getRecord[InstallRecord](ctx, m.store, installObjectKey)
	if errors.Is(getErr, ErrNotFound) {
		in.Status = InstallPending
		in.CreatedAt, in.UpdatedAt = now, now
		if err := createRecord(ctx, m.store, installObjectKey, in); err != nil {
			if errors.Is(err, ErrConflict) {
				return m.EnrollInvite(ctx, token, in)
			}
			return err
		}
		if err := m.after("install-created"); err != nil {
			return err
		}
		current = in
	} else if getErr != nil {
		return getErr
	} else if !sameEnrollment(current, in) || current.Status == InstallRevoked {
		return ErrEnrollmentConflict
	} else if current.Status == InstallActive {
		return nil
	}

	inv, version, err = getRecord[InviteRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	// Re-verify reservation ownership and revocation before spending/activating in case an admin
	// released or revoked the invite concurrently.
	if inv.Schema != schemaVersion || inv.RevokedAt != nil ||
		inv.ReservedInstallID != in.InstallID || inv.ReservedEnrollmentDigest != in.EnrollmentDigest {
		return ErrForbidden
	}
	if inv.SpentAt == nil {
		spent := m.time()
		inv.SpentAt = &spent
		if err := replaceRecord(ctx, m.store, key, version, inv); err != nil {
			if errors.Is(err, ErrConflict) {
				return m.EnrollInvite(ctx, token, in)
			}
			return err
		}
		if err := m.after("spent"); err != nil {
			return err
		}
	}

	current, installVersion, err = getRecord[InstallRecord](ctx, m.store, installObjectKey)
	if err != nil {
		return err
	}
	if current.Status == InstallActive {
		if sameEnrollment(current, in) {
			return nil
		}
		return ErrEnrollmentConflict
	}
	if current.Status != InstallPending || !sameEnrollment(current, in) {
		return ErrEnrollmentConflict
	}
	current.Status, current.UpdatedAt = InstallActive, m.time()
	if err := replaceRecord(ctx, m.store, installObjectKey, installVersion, current); err != nil {
		if errors.Is(err, ErrConflict) {
			return m.EnrollInvite(ctx, token, in)
		}
		return err
	}
	return m.after("activated")
}

func sameEnrollment(current, requested InstallRecord) bool {
	return current.EnrollmentDigest == requested.EnrollmentDigest && sameEnrollmentIdentity(current, requested)
}

func sameEnrollmentIdentity(current, requested InstallRecord) bool {
	return current.Schema == schemaVersion && current.Organization == requested.Organization &&
		current.InstallID == requested.InstallID &&
		current.DevicePublicKey == requested.DevicePublicKey && current.AgeRecipient == requested.AgeRecipient
}

func (m *Manager) LoadActiveInstall(ctx context.Context, id string) (InstallRecord, error) {
	canonicalID, err := uuidParse(id)
	if err != nil {
		return InstallRecord{}, ErrUnknownInstall
	}
	rec, _, err := getRecord[InstallRecord](ctx, m.store, installKey(m.org, canonicalID))
	if errors.Is(err, ErrNotFound) {
		return InstallRecord{}, ErrUnknownInstall
	}
	if err != nil {
		return InstallRecord{}, err
	}
	if rec.Schema != schemaVersion || rec.Organization != m.org {
		return InstallRecord{}, errors.New("invalid install record")
	}
	if rec.Status == InstallRevoked {
		return InstallRecord{}, ErrRevokedInstall
	}
	if rec.Status != InstallActive {
		return InstallRecord{}, ErrUnknownInstall
	}
	return rec, nil
}

var (
	ErrForbidden          = errors.New("enrollment credential refused")
	ErrEnrollmentConflict = errors.New("enrollment conflicts with an existing install")
	ErrUnknownInstall     = errors.New("unknown install")
	ErrRevokedInstall     = errors.New("this install is revoked")
)
