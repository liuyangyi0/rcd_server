package webassets

import (
	"bytes"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

// Validate checks the assets embedded in this executable, not a nearby dist
// directory. Release tooling must call check-web on the final binary.
func Validate() error { return validateBundle(FS()) }

func validateBundle(assets fs.FS) error {
	index, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		return fmt.Errorf("embedded web index.html missing: build manager/web before Go compilation: %w", err)
	}
	if !bytes.Contains(index, []byte(`id="root"`)) {
		return fmt.Errorf("embedded web index.html has no application root")
	}
	references := regexp.MustCompile(`(?:src|href)="(/assets/[^"?#]+)"`).FindAllSubmatch(index, -1)
	entryFound := false
	for _, reference := range references {
		name := strings.TrimPrefix(string(reference[1]), "/")
		data, err := fs.ReadFile(assets, name)
		if err != nil || len(data) == 0 {
			return fmt.Errorf("embedded web asset missing or empty: %s", name)
		}
		entryFound = entryFound || strings.HasSuffix(name, ".js")
	}
	if !entryFound {
		return fmt.Errorf("embedded web index.html has no JavaScript entrypoint")
	}
	return nil
}
