// Package crossfile checks a repository by the names that its files share.
package crossfile

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const mainName = "main"

var (
	testDirectory = regexp.MustCompile(`/(tests?|e2e|__mocks__)/`)

	boundKey = regexp.MustCompile(`^\$ (<|>|<=|>=|===?) (-?\d+)$`)
	equalKey = regexp.MustCompile(`^\$ (is|===?) (\S.*)$`)
	// literal is a constant whose text is its value.
	literal = regexp.MustCompile(
		`^("[^"\\]*"|-?\d+|true|false|null|undefined|True|False|None)$`,
	)
	falseLiteral = regexp.MustCompile(`^(""|0|false|null|undefined|False|None)$`)
	emptyLiteral = regexp.MustCompile(`^(""|\[\]|\{\}|\(\))$`)
	nothing      = regexp.MustCompile(`^(null|undefined)$`)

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
	language outline.Language
	files    []string
	outlines map[string]outline.File
	root     string
	tests    map[string]bool
}

// Check runs the checks that need every file, for one language at a time.
func Check(files []string, outlines map[string]outline.File, root string) ([]Finding, error) {
	var findings []Finding

	for _, language := range []outline.Language{outline.Rust, outline.TypeScript, outline.Python} {
		own := slices.DeleteFunc(slices.Clone(files), func(file string) bool {
			return outline.LanguageFor(file) != language
		})
		repo := repository{language, own, outlines, root, testFiles(own, outlines)}
		findings = slices.Concat(findings, repo.typeTangles(), repo.untestedPaths())

		checks := []func() ([]Finding, error){repo.signatureFindings, repo.typeFindings}
		if language == outline.Rust {
			// Knip and vulture do this for the others.
			checks = append(checks, repo.unusedFunctions)
		}

		for _, check := range checks {
			found, err := check()
			if err != nil {
				return nil, err
			}

			findings = append(findings, found...)
		}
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

			private, err := r.private(file)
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
	outline.Call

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
	outline.Function

	repository

	file  string
	calls []invocation
	// changed are the fields that production code changes.
	changed map[string]bool
}

// signatureFindings reports parameters and results that no caller needs.
func (r repository) signatureFindings() ([]Finding, error) {
	var findings []Finding

	for _, signature := range r.signatures() {
		inputs := signature.inputs()
		found := slices.Concat(inputs, signature.result(), signature.conditions(inputs))

		if signature.Public && len(found) > 0 {
			private, err := r.private(signature.file)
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
// A function that code passes on as a value has unknown callers.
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

	changed := r.uses().set

	for _, file := range r.files {
		if r.tests[file] {
			continue
		}

		for _, function := range r.outlines[file].Functions {
			name := function.Name
			if declared[name] == 1 && !passedOn[name] && allMean(calls[name], function) {
				signatures = append(signatures, signature{function, r, file, calls[name], changed})
			}
		}
	}

	return signatures
}

// allMean reports whether calls, and at least one, can all mean function.
func allMean(calls []invocation, function outline.Function) bool {
	return !function.Fixed && len(calls) > 0 &&
		!slices.ContainsFunc(calls, func(call invocation) bool { return !call.CanMean(function) })
}

// testFiles returns the test files, with those that #[cfg(test)] mod x;
// adds to a crate and the helpers in the directories of tests.
func testFiles(files []string, outlines map[string]outline.File) map[string]bool {
	tests := make(map[string]bool)

	for _, parent := range files {
		if outlines[parent].Test || testDirectory.MatchString(filepath.ToSlash(parent)) &&
			outline.LanguageFor(parent) == outline.TypeScript {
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

	for _, param := range s.Params {
		production, test := s.arguments(param)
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
func (s signature) input(param outline.Param, production, test []string) (string, string) {
	value := production[0]
	differs := func(other string) bool { return other != value }
	other := slices.IndexFunc(test, differs)

	if param.Stored && s.filledLater(param) {
		return "", ""
	}

	switch {
	case slices.ContainsFunc(production, differs):
		return s.mode(param)
	case param.Stored && value == param.Default:
		return s.stored(param, other >= 0)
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

// mode judges a bool that callers set to true and to false.
func (s signature) mode(param outline.Param) (string, string) {
	if !param.Bool || s.Public || outline.ClearSwitch(param.Name) || !s.positional(param) {
		return "", ""
	}

	return "bool_mode_param", fmt.Sprintf(
		"function %q has bool mode parameter %q called with boolean literals", s.Name, param.Name,
	)
}

// filledLater reports a dataclass field that code can change after the
// constructor, also through its default container.
func (s signature) filledLater(param outline.Param) bool {
	return s.changed[param.Name] || param.Default != "" && !literal.MatchString(param.Default)
}

// stored judges a dataclass field that production never gives a value.
func (s signature) stored(param outline.Param, tested bool) (string, string) {
	kind, detail := "unassigned_input", "Remove the field and the code that reads it"
	if tested {
		kind, detail = "test_only_input", "Only tests give it another value"
	}

	return kind, fmt.Sprintf("field %q always has its default %s in production. %s",
		s.Name+"."+param.Name, param.Default, detail)
}

// positional reports a call that gives param without its name, so that the
// call does not say what the value means.
func (s signature) positional(param outline.Param) bool {
	return !param.Field && slices.ContainsFunc(s.calls, func(call invocation) bool {
		_, named := call.Args[param.Key]
		return !named && param.Slot < call.Count
	})
}

// arguments returns what production and test calls pass for param, empty
// where that is not a constant. Files can give one name different constants.
func (s signature) arguments(param outline.Param) ([]string, []string) {
	var production, test []string

	for _, call := range s.calls {
		arg, ok := s.argument(call, param)
		if !ok {
			return nil, nil
		}

		value := arg.Constant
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

func (s signature) argument(call invocation, param outline.Param) (outline.Argument, bool) {
	shift := 0
	// Type::method(value, ..) passes self first.
	if s.Self && !s.Rest && call.Count == s.Slots+1 {
		shift = 1
	} else if call.Count > s.Slots && !s.Rest {
		return outline.Argument{}, false
	}

	return call.Argument(param, shift)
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

func (s signature) condition(condition outline.Condition) (Finding, bool) {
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
func (s signature) decides(call invocation, condition outline.Condition) (bool, bool) {
	arg, ok := call.Args[outline.ReceiverSlot], true
	if condition.Param >= 0 {
		arg, ok = s.argument(call, s.Params[condition.Param])
	}

	if !ok {
		return false, false
	}

	value, known := arg.Known[condition.Key]
	if !known {
		value, known = s.constantDecides(arg.Constant, condition.Key)
	}

	return value == condition.Holds, known
}

// constantDecides returns the value of key when $ is the constant argument.
func (r repository) constantDecides(argument, key string) (bool, bool) {
	if bound := boundKey.FindStringSubmatch(key); bound != nil {
		value, err := strconv.Atoi(argument)
		limit, limitErr := strconv.Atoi(bound[2])

		if err == nil && limitErr == nil {
			return compares(cmp.Compare(value, limit), bound[1]), true
		}
	}

	if r.language != outline.Rust {
		return r.scriptDecides(argument, key)
	}

	switch key {
	case "$":
		return argument == "true", argument == "true" || argument == "false"
	case "$.is_none()":
		return argument == "None", argument == "None"
	case "$.is_empty()":
		empty := slices.Contains([]string{`""`, "&[]", "vec![]", "String::new()"}, argument)

		return empty, empty || strings.HasPrefix(argument, `"`)
	}

	return false, false
}

func compares(order int, operator string) bool {
	switch operator {
	case "<":
		return order < 0
	case "<=":
		return order <= 0
	case ">":
		return order > 0
	case ">=":
		return order >= 0
	default:
		return order == 0
	}
}

// scriptDecides does the same for TypeScript and Python.
func (r repository) scriptDecides(argument, key string) (bool, bool) {
	empty := emptyLiteral.MatchString(argument)
	known := empty || literal.MatchString(argument)

	switch key {
	case "$":
		// An empty array or object is true in TypeScript.
		return !falseLiteral.MatchString(argument) &&
			(!empty || r.language == outline.TypeScript), known
	case "$.length":
		return !empty, empty || strings.HasPrefix(argument, `"`)
	case "$ == null":
		return nothing.MatchString(argument), known
	}

	if !known {
		return false, false
	}

	return equalDecides(argument, key)
}

func equalDecides(argument, key string) (bool, bool) {
	equal := equalKey.FindStringSubmatch(key)
	if equal == nil || !literal.MatchString(equal[2]) {
		return false, false
	}

	// == also finds some values of two kinds equal.
	texts := strings.HasPrefix(argument, `"`) && strings.HasPrefix(equal[2], `"`)

	return argument == equal[2], argument == equal[2] || texts || equal[1] != "=="
}
