// Package nsroots names the directories of an agent's home that CodexFold
// serves. Nothing else in CodexFold may spell them out, so a client that adds
// or renames a directory needs a settings file, not a new build.
package nsroots

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Filename is the optional settings file in the agent's home.
const Filename = ".codexfold-roots.json"

// Root is one served directory. Archived marks files the client has put away,
// for a policy that folds only those.
type Root struct {
	Name     string `json:"name"`
	Archived bool   `json:"archived,omitempty"`
}

var defaults = []Root{{Name: "sessions"}, {Name: "archived_sessions", Archived: true}}

var current atomic.Pointer[[]Root]

// All returns the served directories.
func All() []Root {
	if roots := current.Load(); roots != nil {
		return *roots
	}
	return defaults
}

// Names returns the served directories' names.
func Names() []string {
	roots := All()
	names := make([]string, len(roots))
	for index, root := range roots {
		names[index] = root.Name
	}
	return names
}

// Load applies home's settings file. A home without one serves the defaults;
// one that cannot be understood is an error, since guessing would hide files.
func Load(home string) error {
	file := filepath.Join(home, Filename)
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		current.Store(nil)
		return nil
	}
	if err != nil {
		return fmt.Errorf("read served directories: %w", err)
	}
	var settings struct {
		Roots []Root `json:"roots"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fmt.Errorf("read served directories from %s: %w", file, err)
	}
	if len(settings.Roots) == 0 {
		return fmt.Errorf("%s names no directories", file)
	}
	seen := make(map[string]struct{}, len(settings.Roots))
	for _, root := range settings.Roots {
		if root.Name == "" || strings.HasPrefix(root.Name, ".") || strings.ContainsAny(root.Name, "/\\\x00") {
			return fmt.Errorf("%s: %q is not a directory name", file, root.Name)
		}
		if _, duplicate := seen[root.Name]; duplicate {
			return fmt.Errorf("%s names %q twice", file, root.Name)
		}
		seen[root.Name] = struct{}{}
	}
	current.Store(&settings.Roots)
	return nil
}

// Is reports whether route is a served directory itself, such as "/sessions".
func Is(route string) bool {
	for _, root := range All() {
		if route == "/"+root.Name {
			return true
		}
	}
	return false
}

// Contains reports whether route is a clean path below a served directory.
func Contains(route string) bool {
	if route == "" || strings.ContainsRune(route, 0) || path.Clean(route) != route {
		return false
	}
	for _, root := range All() {
		if strings.HasPrefix(route, "/"+root.Name+"/") {
			return true
		}
	}
	return false
}

// Archived reports whether route is below a directory of put-away files.
func Archived(route string) bool {
	for _, root := range All() {
		if root.Archived && strings.HasPrefix(route, "/"+root.Name+"/") {
			return true
		}
	}
	return false
}
