package crossfile

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

// declaredType is one type whose name no other type has.
type declaredType struct {
	outline.Shape

	file string
}

var (
	runsProgram = regexp.MustCompile(`^(CARGO_BIN_EXE\w*|cargo_bin\w*|Command)$`)
	runsScript  = regexp.MustCompile(
		`^(subprocess|create_subprocess_\w+|runpy|Popen|spawn(Sync)?|` +
			`exec(File)?(Sync)?|execa|execaCommand)$`,
	)
)

type typeUses struct {
	set, testSet     map[string]bool
	read, loose      map[string]bool
	production, test map[string][]outline.Literal
	work             map[string][]fieldWork
	changes          map[string]bool
}

type fieldWork struct {
	outline.FieldWork

	file string
}

func (r repository) uses() typeUses {
	uses := typeUses{
		set: make(map[string]bool), testSet: make(map[string]bool), changes: make(map[string]bool),
		read: make(map[string]bool), loose: make(map[string]bool),
		production: make(map[string][]outline.Literal),
		test:       make(map[string][]outline.Literal),
		work:       make(map[string][]fieldWork),
	}

	for _, file := range r.files {
		found := r.outlines[file].Shapes
		maps.Copy(uses.testSet, found.TestSet)
		maps.Copy(uses.changes, found.Changes)
		maps.Copy(uses.read, found.Read)
		maps.Copy(uses.loose, found.Loose)

		if r.tests[file] {
			maps.Copy(uses.testSet, found.Set)
		} else {
			maps.Copy(uses.set, found.Set)
		}

		for _, literal := range found.Literals {
			side := uses.production
			if literal.Test || r.tests[file] {
				side = uses.test
			}

			side[literal.Type] = append(side[literal.Type], literal)
		}

		if !r.tests[file] {
			for _, work := range found.Work {
				uses.work[work.Type] = append(uses.work[work.Type], fieldWork{work, file})
			}
		}
	}

	return uses
}

func (r repository) typeFindings() ([]Finding, error) {
	types := make(map[string][]declaredType)

	for _, file := range r.files {
		if r.tests[file] {
			continue
		}

		for _, declared := range r.outlines[file].Shapes.Declared {
			types[declared.Name] = append(types[declared.Name], declaredType{declared, file})
		}
	}

	var findings []Finding

	uses := r.uses()
	r.shownObjects(uses)

	for _, name := range slices.Sorted(maps.Keys(types)) {
		if len(types[name]) > 1 {
			continue
		}

		typ := types[name][0]
		findings = append(findings, typ.leaks(uses)...)

		empty := typ.emptyFields(uses)
		if len(empty) == 0 {
			continue
		}

		private, err := r.private(typ.file)
		if err != nil {
			return nil, err
		}

		if private || !typ.Public {
			findings = append(findings, empty...)
		}
	}

	return findings, nil
}

// shownObjects adds the objects that calls write for a parameter of a type.
func (r repository) shownObjects(uses typeUses) {
	for _, signature := range r.signatures() {
		for _, param := range signature.Params {
			slot := strconv.Itoa(param.Slot) + "."

			for _, call := range signature.calls {
				if _, shown := call.Args[slot]; shown && param.Type != "" && !call.Test {
					uses.production[param.Type] = append(
						uses.production[param.Type],
						outline.Literal{Type: param.Type, Pos: call.Pos},
					)
				}
			}
		}
	}
}

// emptyFields reports the fields that every production value of the type
// leaves at zero.
func (t declaredType) emptyFields(uses typeUses) []Finding {
	var findings []Finding

	production, test := uses.production[t.Name], uses.test[t.Name]

	fills := func(name string) func(outline.Literal) bool {
		return func(literal outline.Literal) bool {
			zero, given := literal.Zero[name]
			return given && !zero
		}
	}

	for _, field := range t.Fields {
		if !t.judged(field, uses) || uses.set[field.Name] ||
			len(production) == 0 || slices.ContainsFunc(production, fills(field.Name)) {
			continue
		}

		kind, detail := "unassigned_input", "Remove the field and the code that reads it"
		if uses.testSet[field.Name] || slices.ContainsFunc(test, fills(field.Name)) {
			kind, detail = "test_only_input", "Only tests give it another value"
		}

		findings = append(findings, Finding{
			Kind: kind,
			Message: fmt.Sprintf("field %q always has the zero value in production. %s",
				t.Name+"."+field.Name, detail),
			File: t.file, Pos: field.Pos,
		})
	}

	return findings
}

// judged reports whether literals alone show the values of a field. The
// TypeScript compiler finds a field that is not optional, and Python fills
// fields with calls.
func (t declaredType) judged(field outline.Field, uses typeUses) bool {
	if outline.LanguageFor(t.file) == outline.Rust {
		return !field.Shared
	}

	return field.Optional && uses.read[field.Name] && !uses.loose[t.Name]
}

// leaks reports a type that keeps some fields to itself while several
// functions outside it change another.
func (t declaredType) leaks(uses typeUses) []Finding {
	callers := make(map[string]map[string]bool)
	first := make(map[string]fieldWork)

	for _, work := range uses.work[t.Name] {
		if callers[work.Field] == nil {
			callers[work.Field] = make(map[string]bool)
			first[work.Field] = work
		}

		callers[work.Field][work.Caller] = true
	}

	var leaked, functions []string

	keeps := false

	for _, field := range t.Fields {
		switch {
		case field.Public:
		case len(callers[field.Name]) == 0:
			keeps = true
		case len(callers[field.Name]) > 1:
			leaked = append(leaked, field.Name)
			functions = append(functions, slices.Sorted(maps.Keys(callers[field.Name]))...)
		}
	}

	if !uses.changes[t.Name] || !keeps || len(leaked) == 0 {
		return nil
	}

	slices.Sort(functions)

	return []Finding{{
		Kind: "field_leak",
		Message: fmt.Sprintf("fields of %s are changed outside it (fields: %s; functions: %s)",
			t.Name, strings.Join(leaked, ", "), strings.Join(slices.Compact(functions), ", ")),
		File: first[leaked[0]].file, Pos: first[leaked[0]].Pos,
	}}
}

type place struct {
	file string
	pos  outline.Pos
}

// typeTangles reports the types of one module that all depend on each other
// through their definitions and methods.
func (r repository) typeTangles() []Finding {
	var findings []Finding

	for _, file := range r.files {
		if r.tests[file] {
			continue
		}

		types, mentions := r.outlines[file].Shapes.Declared, r.outlines[file].Shapes.Mentions
		edges := make([][]int, len(types))

		for from, typ := range types {
			for to, other := range types {
				if from != to && mentions[typ.Name][other.Name] {
					edges[from] = append(edges[from], to)
				}
			}
		}

		for _, component := range smellcheck.StronglyConnectedComponents(edges) {
			if len(component) <= smellcheck.TypeTangleLimit {
				continue
			}

			names := make([]string, len(component))
			for index, member := range component {
				names[index] = types[member].Name
			}

			slices.Sort(names)

			findings = append(findings, Finding{
				Kind: "type_tangle",
				Message: fmt.Sprintf("%d types form a dependency cycle: %s",
					len(names), smellcheck.FormatListedNames(names)),
				File: file, Pos: types[slices.Min(component)].Pos,
			})
		}
	}

	return findings
}

// untestedPaths reports the functions that no test can reach. A name in
// reached code reaches every function with that name.
func (r repository) untestedPaths() []Finding {
	reached, mentions := r.words()
	if len(reached) == 0 {
		return nil
	}

	reached[""] = true
	if r.testsRunPrograms() {
		reached[outline.MainBody] = true
	}

	for work := slices.Collect(maps.Keys(reached)); len(work) > 0; {
		name := work[len(work)-1]
		work = work[:len(work)-1]

		if r.language == outline.Rust && runsProgram.MatchString(name) {
			reached[mainName] = true
			name = mainName
		}

		for _, word := range mentions[name] {
			if !reached[word] {
				reached[word] = true
				work = append(work, word)
			}
		}
	}

	return unreached(r.missingPaths(reached), mentions)
}

// words returns the words of test code, and those that each production
// function uses. The words that run without a call by name are under "".
func (r repository) words() (map[string]bool, map[string][]string) {
	tests, mentions := make(map[string]bool), make(map[string][]string)
	loaded := r.loaded()

	for _, file := range r.files {
		reach := r.outlines[file].Reach
		maps.Copy(tests, reach.Tests)

		if loaded[file] {
			mentions[""] = slices.AppendSeq(mentions[""], maps.Keys(reach.Open))
		}

		for name, body := range reach.Functions {
			if r.tests[file] {
				maps.Copy(tests, body)
			} else {
				mentions[name] = slices.AppendSeq(mentions[name], maps.Keys(body))
			}
		}
	}

	return tests, mentions
}

func (r repository) testsRunPrograms() bool {
	return slices.ContainsFunc(r.files, func(file string) bool {
		for word := range r.outlines[file].Reach.Tests {
			if runsScript.MatchString(word) {
				return true
			}
		}

		return false
	})
}

// loaded returns the files whose top level a test runs. A crate loads all of
// its files; TypeScript and Python run a file when another one imports it.
func (r repository) loaded() map[string]bool {
	loaded, modules := make(map[string]bool), make(map[string][]string)
	all := r.language == outline.Rust || r.testsRunPrograms()

	var work []string

	load := func(file string) {
		if !loaded[file] {
			loaded[file] = true
			work = append(work, file)
		}
	}

	for _, file := range r.files {
		name := moduleName(file)
		modules[name] = append(modules[name], file)
		key := strings.TrimSuffix(file, filepath.Ext(file))

		if filepath.Base(key) == "index" {
			modules[key] = append(modules[key], file)
		}

		if all || r.tests[file] || r.outlines[file].Reach.Functions[""] != nil {
			load(file)
		}
	}

	for len(work) > 0 {
		file := work[len(work)-1]
		work = work[:len(work)-1]

		for name := range r.outlines[file].Reach.Loads {
			if dir, suffix, ok := strings.Cut(name, "**/*"); ok {
				r.loadTree(filepath.Join(filepath.Dir(file), dir), suffix, load)
			}

			for _, module := range modules[name] {
				load(module)
			}
		}
	}

	return loaded
}

func (r repository) loadTree(dir, suffix string, load func(string)) {
	prefix := dir + string(filepath.Separator)
	for _, file := range r.files {
		if strings.HasPrefix(file, prefix) && strings.HasSuffix(file, suffix) {
			load(file)
		}
	}
}

// moduleName returns the last part of the path that imports a file: its own
// name, or that of its package for the file a package starts with.
func moduleName(file string) string {
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	if name != "index" && name != "__init__" {
		return name
	}

	dir := filepath.Dir(file)
	if name = filepath.Base(dir); name == "src" || name == "lib" {
		name = filepath.Base(filepath.Dir(dir))
	}

	return name
}

// missingPaths returns the production functions that no test reaches.
func (r repository) missingPaths(reached map[string]bool) map[string]place {
	missing := make(map[string]place)

	for _, file := range r.files {
		if r.tests[file] || filepath.Base(file) == "build.rs" {
			continue
		}

		for _, function := range r.outlines[file].Functions {
			if !function.Fixed && !reached[function.Name] && function.Name != mainName {
				missing[function.Name] = place{file, function.Pos}
			}
		}
	}

	return missing
}

// unreached reports the functions that only production enters, with the
// number of others that only they reach.
func unreached(missing map[string]place, mentions map[string][]string) []Finding {
	inner := make(map[string]bool)

	for name := range missing {
		for _, word := range mentions[name] {
			inner[word] = inner[word] || word != name
		}
	}

	var findings []Finding

	for _, name := range slices.Sorted(maps.Keys(missing)) {
		if inner[name] {
			continue
		}

		others := ""
		if size := groupSize(name, missing, mentions); size > 1 {
			others = fmt.Sprintf(" This group contains %d functions.", size)
		}

		findings = append(findings, Finding{
			Kind: "untested_path",
			Message: fmt.Sprintf("production function %q has no path from a test.%s "+
				"Add a test that requires the behavior or remove the unsupported path", name, others),
			File: missing[name].file, Pos: missing[name].pos,
		})
	}

	return findings
}

// groupSize counts the missing functions that name reaches, itself included.
func groupSize(name string, missing map[string]place, mentions map[string][]string) int {
	group := map[string]bool{name: true}

	for work := []string{name}; len(work) > 0; work = work[1:] {
		for _, word := range mentions[work[0]] {
			if _, found := missing[word]; found && !group[word] {
				group[word] = true
				work = append(work, word)
			}
		}
	}

	return len(group)
}
