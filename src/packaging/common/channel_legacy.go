//go:build !tufpqc

package common

import (
	_ "embed"

	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"
)

//go:embed roots/1.root.json
var trustedRoot []byte

const baseURL = "https://updates.quesma.dev"

func configureChannel(*config.UpdaterConfig) error { return nil }

func checkRootPolicy(*metadata.Metadata[metadata.RootType]) error { return nil }
