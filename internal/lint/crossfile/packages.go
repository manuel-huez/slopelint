package crossfile

import (
	"errors"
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

	npmPrivate = regexp.MustCompile(`"private"\s*:\s*true`)
	npmVersion = regexp.MustCompile(`"version"\s*:`)

	pythonPublished = regexp.MustCompile(`(?m)^(classifiers\s*=|\[project\.urls\])`)
	pythonPrivate   = regexp.MustCompile(`"Private ::`)
)

// private reports whether no code outside the repository can use the package
// that owns file.
func (r repository) private(file string) (bool, error) {
	if r.language == outline.Rust {
		return r.privateCrate(filepath.Dir(file))
	}

	name := "package.json"
	if r.language == outline.Python {
		name = "pyproject.toml"
	}

	manifest, _, err := r.manifest(filepath.Dir(file), name)
	if r.language == outline.Python {
		return !pythonPublished.Match(manifest) || pythonPrivate.Match(manifest), err
	}

	return !npmVersion.Match(manifest) || npmPrivate.Match(manifest), err
}

// manifest returns the nearest file with this name at or above dir and its
// directory, or nothing when the repository has none.
func (r repository) manifest(dir, name string) ([]byte, string, error) {
	for {
		manifest, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			return manifest, dir, err
		}

		if dir == r.root || dir == filepath.Dir(dir) {
			return nil, dir, nil
		}

		dir = filepath.Dir(dir)
	}
}

// privateCrate reports whether the manifest that owns dir, or the workspace
// it inherits from, says that Cargo never publishes the crate.
func (r repository) privateCrate(dir string) (bool, error) {
	manifest, dir, err := r.manifest(dir, "Cargo.toml")
	if err != nil || cargoPrivate.Match(manifest) || !cargoInherited.Match(manifest) {
		return cargoPrivate.Match(manifest), err
	}

	for !cargoWorkspace.Match(manifest) && dir != r.root && dir != filepath.Dir(dir) {
		manifest, dir, err = r.manifest(filepath.Dir(dir), "Cargo.toml")
		if err != nil {
			return false, err
		}
	}

	return cargoWorkspace.Match(manifest) && cargoPrivate.Match(manifest), nil
}
