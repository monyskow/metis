package uiserver

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// appName is what the browser tab and an installed app call the UI: the
// page title and the web app manifest's name and short_name.
const appName = "metis"

// Bundle paths of the files that carry Duck-UI's name and that metis
// answers with its own copy.
const (
	indexPath       = "/index.html"
	appManifestPath = "/manifest.webmanifest"
)

var titlePattern = regexp.MustCompile(`(<title>)[^<]*(</title>)`)

// retitleIndex returns index.html with the text of its <title> replaced by
// appName. It fails when the page has no single <title>, so a Duck-UI
// change is noticed instead of leaving the old name in place unseen.
func retitleIndex(index []byte) ([]byte, error) {
	if n := len(titlePattern.FindAll(index, -1)); n != 1 {
		return nil, fmt.Errorf("index.html has %d <title> elements, want 1", n)
	}
	return titlePattern.ReplaceAll(index, []byte("${1}"+appName+"${2}")), nil
}

// renameManifest returns the web app manifest with name and short_name set
// to appName. All other members stay as the bundle has them.
func renameManifest(manifestJSON []byte) ([]byte, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(manifestJSON, &members); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	name, err := json.Marshal(appName)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"name", "short_name"} {
		if _, ok := members[key]; !ok {
			return nil, fmt.Errorf("manifest has no %q", key)
		}
		members[key] = name
	}
	return json.Marshal(members)
}

// ownPages builds metis's versions of the bundle's index.html and
// manifest.webmanifest, once, when the handler is made. A file that cannot
// be rewritten is left out, so the UI still starts with the bundle's own
// file; TestBundleTitle fails for such a bundle.
func ownPages(read func(name string) ([]byte, error)) map[string]iconFile {
	pages := map[string]iconFile{}
	for path, rewrite := range map[string]func([]byte) ([]byte, error){
		indexPath:       retitleIndex,
		appManifestPath: renameManifest,
	} {
		source, err := read(path[1:])
		if err != nil {
			continue
		}
		data, err := rewrite(source)
		if err != nil {
			continue
		}
		contentType := "text/html; charset=utf-8"
		if path == appManifestPath {
			contentType = "application/manifest+json"
		}
		pages[path] = iconFile{contentType, data}
	}
	return pages
}
