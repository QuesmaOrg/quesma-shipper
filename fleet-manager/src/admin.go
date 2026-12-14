package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
)

type OrganizationSummary struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

func (m *Manager) ListOrganizations(ctx context.Context) ([]OrganizationSummary, error) {
	const prefix = "v1/organization="
	organizations, err := m.store.ListPrefixes(ctx, prefix, "/")
	if err != nil {
		return nil, err
	}
	out := make([]OrganizationSummary, len(organizations))
	found := make([]bool, len(organizations))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(16)
	for i, organization := range organizations {
		slug := strings.TrimSuffix(strings.TrimPrefix(organization, prefix), "/")
		if organization != prefix+slug+"/" {
			continue
		}
		if !orgPattern.MatchString(slug) {
			continue
		}
		scoped, _ := m.ForOrganization(slug)
		group.Go(func() error {
			cfg, _, err := scoped.LoadConfig(ctx)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			out[i] = OrganizationSummary{Slug: slug, DisplayName: cfg.DisplayName}
			found[i] = true
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	summaries := make([]OrganizationSummary, 0, len(organizations))
	for i, ok := range found {
		if ok {
			summaries = append(summaries, out[i])
		}
	}
	slices.SortFunc(summaries, func(a, b OrganizationSummary) int { return strings.Compare(a.Slug, b.Slug) })
	return summaries, nil
}

// listRecords fails on the first record it cannot read or check: these lists are authoritative.
func listRecords[T any](ctx context.Context, m *Manager, kind string, check func(*T) error) ([]T, error) {
	objects, err := m.store.List(ctx, controlPrefix(m.org)+kind+"/")
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(objects))
	for _, object := range objects {
		rec, _, err := getRecord[T](ctx, m.store, object.Key)
		if err != nil {
			return nil, err
		}
		if err := check(&rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func (m *Manager) ListGrants(ctx context.Context) ([]GrantRecord, error) {
	return listRecords(ctx, m, "grants", func(rec *GrantRecord) error {
		if rec.Schema != schemaVersion {
			return fmt.Errorf("grant %s has unsupported schema", rec.ID)
		}
		rec.SecretDigest = ""
		return nil
	})
}

func (m *Manager) ListInvites(ctx context.Context) ([]InviteRecord, error) {
	return listRecords(ctx, m, "invites", func(rec *InviteRecord) error {
		if rec.Schema != schemaVersion {
			return fmt.Errorf("invite %s has unsupported schema", rec.ID)
		}
		rec.SecretDigest = ""
		return nil
	})
}

func (m *Manager) ListInstalls(ctx context.Context) ([]InstallRecord, error) {
	return listRecords(ctx, m, "installs", func(rec *InstallRecord) error {
		if rec.Schema != schemaVersion {
			return fmt.Errorf("install %s has unsupported schema", rec.InstallID)
		}
		return nil
	})
}

func (m *Manager) RevokeGrant(ctx context.Context, id string) error {
	canonical, err := uuidParse(id)
	if err != nil {
		return errors.New("grant id is not a UUID")
	}
	key := grantKey(m.org, canonical)
	rec, version, err := getRecord[GrantRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	if rec.RevokedAt != nil {
		return nil
	}
	now := m.time()
	rec.RevokedAt = &now
	return replaceRecord(ctx, m.store, key, version, rec)
}

// MintPartnerCredential replaces any earlier credential, which stops working on the next request.
func (m *Manager) MintPartnerCredential(ctx context.Context) (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	credential := partnerPrefix + base64.RawURLEncoding.EncodeToString(secret)
	digest := sha256.Sum256([]byte(credential))
	rec := PartnerCredentialRecord{Schema: schemaVersion, SecretDigest: hex.EncodeToString(digest[:]), CreatedAt: m.time()}
	key := partnerCredentialKey(m.org)
	current, version, err := getRecord[PartnerCredentialRecord](ctx, m.store, key)
	switch {
	case errors.Is(err, ErrNotFound):
		err = createRecord(ctx, m.store, key, rec)
	case err == nil && current.RevokedAt == nil:
		// Replacing would cut the partner off at once; a provisioning script run twice must not.
		err = ErrConflict
	case err == nil:
		err = replaceRecord(ctx, m.store, key, version, rec)
	}
	if err != nil {
		return "", err
	}
	return credential, nil
}

func (m *Manager) RevokePartnerCredential(ctx context.Context) error {
	key := partnerCredentialKey(m.org)
	rec, version, err := getRecord[PartnerCredentialRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	if rec.RevokedAt != nil {
		return nil
	}
	now := m.time()
	rec.RevokedAt = &now
	return replaceRecord(ctx, m.store, key, version, rec)
}

func (m *Manager) RevokeInvite(ctx context.Context, id string) error {
	canonical, err := uuidParse(id)
	if err != nil {
		return errors.New("invite id is not a UUID")
	}
	key := inviteKey(m.org, canonical)
	rec, version, err := getRecord[InviteRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	if rec.RevokedAt != nil {
		return nil
	}
	now := m.time()
	rec.RevokedAt = &now
	return replaceRecord(ctx, m.store, key, version, rec)
}

func (m *Manager) RevokeInstall(ctx context.Context, id string) error {
	canonical, err := uuidParse(id)
	if err != nil {
		return errors.New("install id is not a UUID")
	}
	key := installKey(m.org, canonical)
	rec, version, err := getRecord[InstallRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	if rec.Status == InstallRevoked {
		return nil
	}
	now := m.time()
	rec.Status, rec.RevokedAt, rec.UpdatedAt = InstallRevoked, &now, now
	return replaceRecord(ctx, m.store, key, version, rec)
}

func (m *Manager) ReleaseInvite(ctx context.Context, id string) error {
	canonical, err := uuidParse(id)
	if err != nil {
		return errors.New("invite id is not a UUID")
	}
	key := inviteKey(m.org, canonical)
	rec, version, err := getRecord[InviteRecord](ctx, m.store, key)
	if err != nil {
		return err
	}
	if rec.SpentAt != nil {
		return errors.New("a spent invite cannot be released")
	}
	if rec.ReservedInstallID == "" {
		return nil
	}
	install, _, installErr := getRecord[InstallRecord](ctx, m.store, installKey(m.org, rec.ReservedInstallID))
	if installErr == nil && install.Status != InstallRevoked {
		return errors.New("reservation install exists and is not revoked")
	}
	if installErr != nil && !errors.Is(installErr, ErrNotFound) {
		return installErr
	}
	rec.ReservedInstallID, rec.ReservedEnrollmentDigest, rec.ReservedAt = "", "", nil
	return replaceRecord(ctx, m.store, key, version, rec)
}

func recordIDFromKey(key string) string {
	return strings.TrimSuffix(path.Base(key), ".json")
}
