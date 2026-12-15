package main

import (
	"context"
	"errors"
	"log"
	"maps"
)

// Install names and metadata, written to each install's own root. Reads fan out over the installs list rather
// than listing the payload prefix: on S3 the runtime identity is granted a listing of control/ and of
// the organization roots, never of an install's objects (GCS can only grant listing bucket-wide).

func (m *Manager) LoadTags(ctx context.Context, installID string) (TagsRecord, string, error) {
	canonical, err := uuidParse(installID)
	if err != nil {
		return TagsRecord{}, "", errors.New("install id is not a UUID")
	}
	return getRecord[TagsRecord](ctx, m.store, tagsKey(m.org, canonical))
}

// SetTag names an install, or clears the name when given an empty one — the way back to showing the
// install id. A revoked install can still be renamed: names are for reading what it already wrote.
func (m *Manager) SetTag(ctx context.Context, installID, name string) error {
	return m.setTag(ctx, installID, name, false)
}

func (m *Manager) setTag(ctx context.Context, installID, name string, ifMissing bool) error {
	if name != "" {
		if err := validateHumanName("install name", name); err != nil {
			return err
		}
	}
	return m.updateTags(ctx, installID, func(rec *TagsRecord) error {
		if !ifMissing || rec.Name == "" {
			rec.Name = name
		}
		return nil
	})
}

// Retry against the latest record so name changes and disjoint metadata edits never erase one another.
func (m *Manager) updateTags(ctx context.Context, installID string, update func(*TagsRecord) error) error {
	canonical, err := uuidParse(installID)
	if err != nil {
		return errors.New("install id is not a UUID")
	}
	if _, _, err := getRecord[InstallRecord](ctx, m.store, installKey(m.org, canonical)); err != nil {
		return err
	}
	key := tagsKey(m.org, canonical)
	for range 8 {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, version, err := getRecord[TagsRecord](ctx, m.store, key)
		missing := errors.Is(err, ErrNotFound)
		if missing {
			current = TagsRecord{Schema: schemaVersion, InstallID: canonical}
		} else if err != nil {
			return err
		} else if current.Schema != schemaVersion || current.InstallID != canonical {
			return errors.New("invalid install tags record")
		}
		rec := current
		rec.Metadata = maps.Clone(current.Metadata)
		if err := update(&rec); err != nil {
			return err
		}
		if !missing && rec.Name == current.Name && maps.Equal(rec.Metadata, current.Metadata) {
			return nil
		}
		// This is the one object the service writes outside control/; an update that leaves nothing
		// to say does not create it.
		if missing && rec.Name == "" && len(rec.Metadata) == 0 {
			return nil
		}
		rec.UpdatedAt = m.time()
		if missing {
			err = createRecord(ctx, m.store, key, rec)
		} else {
			err = replaceRecord(ctx, m.store, key, version, rec)
		}
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}

// ListTags returns every install's tags record, named or not. A record whose metadata this version
// cannot vouch for -- one a later version wrote, say -- keeps its name and loses the metadata, and
// the log says so: a name must not vanish from the table because a field beside it did.
func (m *Manager) ListTags(ctx context.Context, logger *log.Logger) ([]TagsRecord, error) {
	installs, err := m.ListInstalls(ctx)
	if err != nil {
		return nil, err
	}
	return collect(len(installs), func(i int) (TagsRecord, bool) {
		installID := installs[i].InstallID
		rec, _, err := getRecord[TagsRecord](ctx, m.store, tagsKey(m.org, installID))
		if err != nil || rec.InstallID != installID || rec.Schema != schemaVersion {
			return rec, false
		}
		if err := validateMetadata(rec.Metadata); err != nil {
			logger.Printf("tags for install %s carry unusable metadata, listed without it: %v", installID, err)
			rec.Metadata = nil
		}
		return rec, true
	}), nil
}
