// Package rust checks a Rust repository by the names that its files share.
package rust

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const mainName = "main"

var (
	cargoPrivate   = regexp.MustCompile(`(?m)^publish\s*=\s*(false|\[\s*\])`)
	cargoInherited = regexp.MustCompile(
		`(?m)^publish(\.workspace\s*=\s*true|\s*=\s*\{\s*workspace\s*=\s*true)`,
	)
	cargoWorkspace = regexp.MustCompile(`(?m)^\[workspace`)

	boundKey = regexp.MustCompile(`^\$ (<|>|==) (-?\d+)$`)

	comparisons = map[int]string{-1: "<", 0: "==", 1: ">"}

	// namedConstant is a constant without the type or module that owns it.
	namedConstant = regexp.MustCompile(`^&?(Self::)?[A-Z][A-Z0-9_]+$`)
)

// Finding is one fault at a place in a file.
type Finding struct {
	File    string
	Pos     outline.Pos
	Kind    string
	Message string
}

type repository struct {
	files    []string
	outlines map[string]outline.File
	root     string
	tests    map[string]bool
}

// Check runs the Rust checks that need every file.
func Check(files []string, outlines map[string]outline.File, root string) ([]Finding, error) {
	repo := repository{files, outlines, root, testFiles(files, outlines)}
	findings := slices.Concat(repo.typeTangles(), repo.untestedPaths())

	for _, check := range []func() ([]Finding, error){
		repo.unusedFunctions, repo.signatureFindings, repo.typeFindings,
	} {
		found, err := check()
		if err != nil {
			return nil, err
		}

		findings = append(findings, found...)
	}

	return findings, nil
}

// unusedFunctions reports pub functions whose name no Rust file uses
// in a way that can mean them. rustc reports only functions that are not pub.
// Crates that Cargo can publish are left out: code elsewhere may use them.
func (r repository) unusedFunctions() ([]Finding, error) {
	calls, names := make(map[string]bool), make(map[string]bool)

	for _, file := range r.files {
		for name := range r.outlines[file].Uses.Calls {
			calls[name] = true
		}

		for name := range r.outlines[file].Uses.Names {
			names[name] = true
		}
	}

	var findings []Finding

	for _, file := range r.files {
		for _, function := range r.outlines[file].Functions {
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

			private, err := privateCrate(filepath.Dir(file), r.root)
			if err != nil {
				return nil, err
			}

			if private {
				findings = append(findings, Finding{
					Kind:    "dead_code",
					Message: fmt.Sprintf("public function %q is never used", function.Name),
					File:    file, Pos: function.Pos,
				})
			}
		}
	}

	return findings, nil
}

type invocation struct {
	outline.RustCall

	file string
}

func (c invocation) production() bool { return !c.Test }

func (c invocation) side() string {
	if c.Test {
		return "test"
	}

	return "production"
}

// signature is one function whose name no other function has, so each
// call by that name is a call to it.
type signature struct {
	outline.RustFunction

	file  string
	root  string
	calls []invocation
}

// signatureFindings reports parameters and results that no caller needs.
func (r repository) signatureFindings() ([]Finding, error) {
	var findings []Finding

	for _, signature := range r.signatures() {
		inputs := signature.inputs()
		found := slices.Concat(inputs, signature.result(), signature.conditions(inputs))

		if signature.Public && len(found) > 0 {
			private, err := privateCrate(filepath.Dir(signature.file), r.root)
			if err != nil {
				return nil, err
			}

			if !private {
				continue
			}
		}

		findings = append(findings, found...)
	}

	return findings, nil
}

// signatures returns the production functions whose callers are all known.
// Names stand for types: a call that means something else can only hide a
// finding. A function that code passes on as a value has unknown callers.
func (r repository) signatures() []signature {
	declared, passedOn := make(map[string]int), make(map[string]bool)
	calls := make(map[string][]invocation)

	for _, file := range r.files {
		for _, function := range r.outlines[file].Functions {
			declared[function.Name]++
		}

		maps.Copy(passedOn, r.outlines[file].Uses.Values)

		for _, call := range r.outlines[file].Calls {
			call.Test = call.Test || r.tests[file]
			calls[call.Name] = append(calls[call.Name], invocation{call, file})
		}
	}

	var signatures []signature

	for _, file := range r.files {
		if r.tests[file] {
			continue
		}

		for _, function := range r.outlines[file].Functions {
			name := function.Name
			if !function.Fixed && declared[name] == 1 && !passedOn[name] && len(calls[name]) > 0 {
				signatures = append(signatures, signature{function, file, r.root, calls[name]})
			}
		}
	}

	return signatures
}

// testFiles returns the test files, with those that #[cfg(test)] mod x;
// adds to a crate.
func testFiles(files []string, outlines map[string]outline.File) map[string]bool {
	tests := make(map[string]bool)

	for _, parent := range files {
		if outlines[parent].Test {
			tests[parent] = true
		}

		dir := strings.TrimSuffix(parent, ".rs")
		switch filepath.Base(dir) {
		case "mod", "lib", mainName:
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

func (s signature) finding(kind string, pos outline.Pos, format string, args ...any) Finding {
	return Finding{
		Kind:    kind,
		Message: fmt.Sprintf(format, args...),
		File:    s.file, Pos: pos,
	}
}

// caller locates one caller, in production code if there is one.
func (s signature) caller() string {
	return s.locate(s.calls[max(0, slices.IndexFunc(s.calls, invocation.production))])
}

func (s signature) locate(call invocation) string {
	path, err := filepath.Rel(s.root, call.file)
	if err != nil {
		path = call.file
	}

	return fmt.Sprintf("%s:%d", filepath.ToSlash(path), call.Pos.Line)
}

func (s signature) inputs() []Finding {
	var findings []Finding

	for index, param := range s.Params {
		production, test := s.arguments(index)
		if len(production) == 0 || slices.Contains(production, "") {
			continue
		}

		if kind, message := s.input(param, production, test); kind != "" {
			findings = append(findings, Finding{
				Kind: kind, Message: message, File: s.file, Pos: param.Pos,
			})
		}
	}

	return findings
}

// input judges a parameter that production only gives constants.
func (s signature) input(param outline.RustParam, production, test []string) (string, string) {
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
	case other >= 0 && test[other] != "" && !namedConstant.MatchString(value):
		return "test_only_parameter", fmt.Sprintf(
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
func (s signature) arguments(index int) ([]string, []string) {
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
		if namedConstant.MatchString(value) && call.file != s.calls[0].file {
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

func (s signature) result() []Finding {
	used := func(test bool) bool {
		return slices.ContainsFunc(s.calls, func(call invocation) bool {
			return call.Test == test && !call.Dropped
		})
	}

	switch {
	case s.Result != "" && !used(false) && !used(true):
		return []Finding{
			s.finding(
				"unused_result",
				s.Pos,
				"result of %q is never read by production or test callers. Discarded in %s",
				s.Name,
				s.caller(),
			),
		}
	case s.Result != "" && !used(false) && slices.ContainsFunc(s.calls, invocation.production):
		return []Finding{
			s.finding(
				"test_only_result",
				s.Pos,
				"result of %q is used by a test but no production caller reads it. Discarded in %s",
				s.Name,
				s.caller(),
			),
		}
	case s.Constant != "":
		return []Finding{
			s.finding(
				"constant_result",
				s.Pos,
				"result of %q is always %s on normal return. Preserve the work and simplify callers including %s",
				s.Name,
				s.Constant,
				s.caller(),
			),
		}
	default:
		return nil
	}
}

// conditions reports the conditions about a parameter that callers decide.
// A finding on the parameter in inputs also covers its conditions.
func (s signature) conditions(inputs []Finding) []Finding {
	var findings []Finding

	for _, condition := range s.Conditions {
		if condition.Param >= 0 && slices.ContainsFunc(inputs, func(finding Finding) bool {
			return finding.Kind != "bool_mode_param" &&
				finding.Pos == s.Params[condition.Param].Pos
		}) {
			continue
		}

		if finding, ok := s.condition(condition); ok {
			findings = append(findings, finding)
		}
	}

	return findings
}

func (s signature) condition(condition outline.RustCondition) (Finding, bool) {
	var (
		always  bool
		decided bool
		other   *invocation
	)

	// Production callers come first, so that other can only be a test.
	calls := slices.Clone(s.calls)
	slices.SortStableFunc(
		calls,
		func(a, b invocation) int { return strings.Compare(a.side(), b.side()) },
	)

	for index, call := range calls {
		holds, known := s.decides(call, condition)

		switch {
		case !known:
			return Finding{}, false
		case !decided:
			always, decided = holds, true
		case holds != always && !call.Test:
			return Finding{}, false
		case holds != always:
			other = &calls[index]
		}
	}

	if calls[0].Test {
		return Finding{}, false
	}

	if other != nil {
		return s.finding("test_only_guard", condition.Pos,
			"condition %q in %q is %t for production calls and %t for a test at %s",
			condition.Text, s.Name, always, !always, s.locate(*other)), true
	}

	return s.finding(condition.Kind, condition.Pos,
		"condition %q is always %t here; every caller of %q guarantees it, such as %s",
		condition.Text, always, s.Name, s.caller()), true
}

// decides returns the value that call gives to condition.
func (s signature) decides(call invocation, condition outline.RustCondition) (bool, bool) {
	index := condition.Param
	if s.Self && len(call.Args) == len(s.Params)+1 {
		// Type::method(value, ..) passes self first.
		index++
	} else if len(call.Args) != len(s.Params) {
		return false, false
	}

	value, known := call.Known[index][condition.Key]
	if !known && index >= 0 {
		value, known = constantDecides(call.Args[index], condition.Key)
	}

	return value == condition.Holds, known
}

// constantDecides returns the value of key when $ is the constant argument.
func constantDecides(argument, key string) (bool, bool) {
	switch key {
	case "$":
		return argument == "true", argument == "true" || argument == "false"
	case "$.is_none()":
		return argument == "None", argument == "None"
	case "$.is_empty()":
		empty := slices.Contains([]string{`""`, "&[]", "vec![]", "String::new()"}, argument)

		return empty, empty || strings.HasPrefix(argument, `"`)
	}

	bound := boundKey.FindStringSubmatch(key)
	if bound == nil {
		return false, false
	}

	value, err := strconv.Atoi(argument)
	limit, limitErr := strconv.Atoi(bound[2])

	return comparisons[cmp.Compare(value, limit)] == bound[1], err == nil && limitErr == nil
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
