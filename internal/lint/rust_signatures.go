package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

var (
	cargoPrivate   = regexp.MustCompile(`(?m)^publish\s*=\s*(false|\[\s*\])`)
	cargoInherited = regexp.MustCompile(
		`(?m)^publish(\.workspace\s*=\s*true|\s*=\s*\{\s*workspace\s*=\s*true)`,
	)
	cargoWorkspace = regexp.MustCompile(`(?m)^\[workspace`)

	// rustNamedConstant is a constant without the type or module that owns it.
	rustNamedConstant = regexp.MustCompile(`^&?(Self::)?[A-Z][A-Z0-9_]+$`)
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
		for _, function := range outlines[file].Functions {
			if !function.Public || function.Fixed {
				continue
			}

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

type rustCall struct {
	outline.RustCall

	file string
}

func (c rustCall) production() bool { return !c.Test }

// rustSignature is one function whose name no other function has, so each
// call by that name is a call to it.
type rustSignature struct {
	outline.RustFunction

	file  string
	root  string
	calls []rustCall
}

// checkRustSignatures reports parameters and results that no caller needs.
func checkRustSignatures(
	files []string,
	outlines map[string]outline.File,
	root string,
) ([]Issue, error) {
	var issues []Issue

	for _, signature := range rustSignatures(files, outlines, root) {
		found := slices.Concat(signature.inputs(), signature.result())

		if signature.Public && len(found) > 0 {
			private, err := privateCrate(filepath.Dir(signature.file), root)
			if err != nil {
				return nil, err
			}

			if !private {
				continue
			}
		}

		issues = append(issues, found...)
	}

	return issues, nil
}

// rustSignatures returns the production functions whose callers are all known.
// Names stand for types: a call that means something else can only hide a
// finding. A function that code passes on as a value has unknown callers.
func rustSignatures(
	files []string,
	outlines map[string]outline.File,
	root string,
) []rustSignature {
	tests := rustTestFiles(files, outlines)
	declared, passedOn := make(map[string]int), make(map[string]bool)
	calls := make(map[string][]rustCall)

	for _, file := range files {
		for _, function := range outlines[file].Functions {
			declared[function.Name]++
		}

		maps.Copy(passedOn, outlines[file].Uses.Values)

		for _, call := range outlines[file].Calls {
			call.Test = call.Test || tests[file]
			calls[call.Name] = append(calls[call.Name], rustCall{RustCall: call, file: file})
		}
	}

	var signatures []rustSignature

	for _, file := range files {
		if tests[file] {
			continue
		}

		for _, function := range outlines[file].Functions {
			name := function.Name
			if !function.Fixed && declared[name] == 1 && !passedOn[name] && len(calls[name]) > 0 {
				signatures = append(signatures, rustSignature{function, file, root, calls[name]})
			}
		}
	}

	return signatures
}

// rustTestFiles returns the test files, with those that #[cfg(test)] mod x;
// adds to a crate.
func rustTestFiles(files []string, outlines map[string]outline.File) map[string]bool {
	tests := make(map[string]bool)

	for _, parent := range files {
		if outlines[parent].Test {
			tests[parent] = true
		}

		dir := strings.TrimSuffix(parent, ".rs")
		switch filepath.Base(dir) {
		case "mod", "lib", "main":
			dir = filepath.Dir(dir)
		}

		for _, name := range outlines[parent].TestModules {
			module := filepath.Join(dir, name)
			for _, file := range files {
				if file == module+".rs" ||
					strings.HasPrefix(file, module+string(filepath.Separator)) {
					tests[file] = true
				}
			}
		}
	}

	return tests
}

func (s rustSignature) issue(kind string, pos outline.Pos, format string, args ...any) Issue {
	return Issue{
		Kind:     kind,
		Message:  fmt.Sprintf(format, args...),
		position: scriptPosition(s.file, pos),
	}
}

// caller locates one caller, in production code if there is one.
func (s rustSignature) caller() string {
	call := s.calls[max(0, slices.IndexFunc(s.calls, rustCall.production))]

	path, err := filepath.Rel(s.root, call.file)
	if err != nil {
		path = call.file
	}

	return fmt.Sprintf("%s:%d", filepath.ToSlash(path), call.Pos.Line)
}

func (s rustSignature) inputs() []Issue {
	var issues []Issue

	for index, param := range s.Params {
		production, test := s.arguments(index)
		if len(production) == 0 || slices.Contains(production, "") {
			continue
		}

		if kind, message := s.input(param, production, test); kind != "" {
			issues = append(issues, Issue{
				Kind: kind, Message: message, position: scriptPosition(s.file, param.Pos),
			})
		}
	}

	return issues
}

// input judges a parameter that production only gives constants.
func (s rustSignature) input(param outline.RustParam, production, test []string) (string, string) {
	value := production[0]
	differs := func(other string) bool { return other != value }
	other := slices.IndexFunc(test, differs)

	switch {
	case slices.ContainsFunc(production, differs):
		if param.Bool && !s.Public && !outline.ClearSwitch(param.Name) {
			return "bool_mode_param", fmt.Sprintf(
				"function %q has bool mode parameter %q called with boolean literals",
				s.Name, param.Name,
			)
		}
	case other < 0 && len(s.calls) > 1:
		return "api_overkill", fmt.Sprintf(
			"parameter %q of %q always receives %s across production and test calls. Simplify the signature and its callers including %s",
			param.Name,
			s.Name,
			value,
			s.caller(),
		)
	case other >= 0 && test[other] != "" && !rustNamedConstant.MatchString(value):
		return testOnlyParameterKind, fmt.Sprintf(
			"parameter %q of %q always receives %s in production. A test passes %s. Check whether the option belongs in the production API",
			param.Name,
			s.Name,
			value,
			test[other],
		)
	}

	return "", ""
}

// arguments returns what production and test calls pass at index, empty
// where that is not a constant. Files can give one name different constants.
func (s rustSignature) arguments(index int) ([]string, []string) {
	var production, test []string

	for _, call := range s.calls {
		args := call.Args
		// Type::method(value, ..) passes self first.
		if s.Self && len(args) == len(s.Params)+1 {
			args = args[1:]
		}

		if len(args) != len(s.Params) {
			return nil, nil
		}

		value := args[index]
		if rustNamedConstant.MatchString(value) && call.file != s.calls[0].file {
			value = ""
		}

		if call.Test {
			test = append(test, value)
		} else {
			production = append(production, value)
		}
	}

	return production, test
}

func (s rustSignature) result() []Issue {
	used := func(test bool) bool {
		return slices.ContainsFunc(s.calls, func(call rustCall) bool {
			return call.Test == test && !call.Dropped
		})
	}

	switch {
	case s.Result != "" && !used(false) && !used(true):
		return []Issue{
			s.issue(
				"unused_result",
				s.Pos,
				"result of %q is never read by production or test callers. Discarded in %s",
				s.Name,
				s.caller(),
			),
		}
	case s.Result != "" && !used(false) && slices.ContainsFunc(s.calls, rustCall.production):
		return []Issue{
			s.issue(
				"test_only_result",
				s.Pos,
				"result of %q is used by a test but no production caller reads it. Discarded in %s",
				s.Name,
				s.caller(),
			),
		}
	default:
		return nil
	}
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
