package webassets

import (
	"bytes"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

var (
	assetReferencePattern = regexp.MustCompile(`(?:src|href)="(/assets/[^"?#]+)"`)
	linkTagPattern        = regexp.MustCompile(`(?i)<link\b[^>]*>`)
	rootHrefAttrPattern   = regexp.MustCompile(`(?i)\bhref="(/[^/"?#][^"?#]*)"`)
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
	checked := make(map[string]struct{})
	checkAsset := func(raw string) (string, error) {
		cleaned := path.Clean(raw)
		name := strings.TrimPrefix(cleaned, "/")
		if name == "" || !fs.ValidPath(name) {
			return "", fmt.Errorf("embedded web asset path is invalid: %s", raw)
		}
		if _, seen := checked[name]; seen {
			return name, nil
		}
		checked[name] = struct{}{}
		data, readErr := fs.ReadFile(assets, name)
		if readErr != nil || len(data) == 0 {
			return "", fmt.Errorf("embedded web asset missing or empty: %s", name)
		}
		return name, nil
	}

	references := assetReferencePattern.FindAllSubmatch(index, -1)
	entryFound := false
	for _, reference := range references {
		name, checkErr := checkAsset(string(reference[1]))
		if checkErr != nil {
			return checkErr
		}
		entryFound = entryFound || strings.HasSuffix(name, ".js")
	}
	for _, tag := range linkTagPattern.FindAll(index, -1) {
		for _, match := range rootHrefAttrPattern.FindAllSubmatch(tag, -1) {
			if _, checkErr := checkAsset(string(match[1])); checkErr != nil {
				return checkErr
			}
		}
	}
	if !entryFound {
		return fmt.Errorf("embedded web index.html has no JavaScript entrypoint")
	}
	return nil
}
