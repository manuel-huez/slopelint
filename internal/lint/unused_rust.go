package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

var (
	cargoPrivate   = regexp.MustCompile(`(?m)^publish\s*=\s*(false|\[\s*\])`)
	cargoInherited = regexp.MustCompile(
		`(?m)^publish(\.workspace\s*=\s*true|\s*=\s*\{\s*workspace\s*=\s*true)`,
	)
	cargoWorkspace = regexp.MustCompile(`(?m)^\[workspace`)
)

// checkUnusedRustFunctions reports pub functions whose name no Rust file uses
// in a way that can mean them. rustc reports only functions that are not pub.
// Crates that Cargo can publish are left out: code elsewhere may use them.
func checkUnusedRustFunctions(
	files []string,
	outlines map[string]outline.File,
	root string,
) ([]Issue, error) {
	calls, names := make(map[string]bool), make(map[string]bool)

	for _, file := range files {
		for name := range outlines[file].Uses.Calls {
			calls[name] = true
		}

		for name := range outlines[file].Uses.Names {
			names[name] = true
		}
	}

	var issues []Issue

	for _, file := range files {
		for _, function := range outlines[file].Publics {
			used := names
			if function.Method {
				used = calls
			}

			if used[function.Name] {
				continue
			}

			private, err := privateCrate(filepath.Dir(file), root)
			if err != nil {
				return nil, err
			}

			if private {
				issues = append(issues, Issue{
					Kind:     "dead_code",
					Message:  fmt.Sprintf("public function %q is never used", function.Name),
					position: scriptPosition(file, function.Pos),
				})
			}
		}
	}

	return issues, nil
}

// privateCrate reports whether the manifest that owns dir, or the workspace
// it inherits from, says that Cargo never publishes the crate.
func privateCrate(dir, root string) (bool, error) {
	inherited := false

	for {
		manifest, err := os.ReadFile(filepath.Join(dir, "Cargo.toml"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}

		if err == nil && (!inherited || cargoWorkspace.Match(manifest)) {
			if cargoPrivate.Match(manifest) {
				return true, nil
			}

			if inherited || !cargoInherited.Match(manifest) {
				return false, nil
			}

			inherited = true
		}

		if dir == root || dir == filepath.Dir(dir) {
			return false, nil
		}

		dir = filepath.Dir(dir)
	}
}
