package rust

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

// declaredType is one type whose name no other type has.
type declaredType struct {
	outline.RustType

	file string
}

// runsProgram matches the words of a test that starts the program itself.
var runsProgram = regexp.MustCompile(`^(CARGO_BIN_EXE\w*|cargo_bin\w*|Command)$`)

type typeUses struct {
	set, testSet     map[string]bool
	production, test map[string][]outline.RustLiteral
	work             map[string][]fieldWork
	changes          map[string]bool
}

type fieldWork struct {
	outline.RustFieldWork

	file string
}

func (r repository) uses() typeUses {
	uses := typeUses{
		set: make(map[string]bool), testSet: make(map[string]bool), changes: make(map[string]bool),
		production: make(map[string][]outline.RustLiteral),
		test:       make(map[string][]outline.RustLiteral),
		work:       make(map[string][]fieldWork),
	}

	for _, file := range r.files {
		found := r.outlines[file].RustTypes
		maps.Copy(uses.testSet, found.TestSet)
		maps.Copy(uses.changes, found.Changes)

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

		for _, declared := range r.outlines[file].RustTypes.Declared {
			types[declared.Name] = append(types[declared.Name], declaredType{declared, file})
		}
	}

	var findings []Finding

	uses := r.uses()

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

		private, err := privateCrate(filepath.Dir(typ.file), r.root)
		if err != nil {
			return nil, err
		}

		if private || !typ.Public {
			findings = append(findings, empty...)
		}
	}

	return findings, nil
}

// emptyFields reports the fields that every production value of the type
// leaves at zero.
func (t declaredType) emptyFields(uses typeUses) []Finding {
	var findings []Finding

	production, test := uses.production[t.Name], uses.test[t.Name]

	fills := func(name string) func(outline.RustLiteral) bool {
		return func(literal outline.RustLiteral) bool {
			zero, given := literal.Zero[name]
			return given && !zero
		}
	}

	for _, field := range t.Fields {
		if field.Shared || uses.set[field.Name] ||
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

		types, mentions := r.outlines[file].RustTypes.Declared, r.outlines[file].RustTypes.Mentions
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
	mentions := make(map[string][]string)
	reached := make(map[string]bool)
	tested := false

	var work []string

	reach := func(words map[string]bool) {
		for word := range words {
			if runsProgram.MatchString(word) {
				word = mainName
			}

			if !reached[word] {
				reached[word] = true
				work = append(work, word)
			}
		}
	}

	for _, file := range r.files {
		words := r.outlines[file].Words
		tested = tested || len(words.Tests) > 0
		reach(words.Tests)

		for word := range words.Open {
			mentions[""] = append(mentions[""], word)
		}

		for name, body := range words.Functions {
			if r.tests[file] {
				reach(body)
			} else {
				mentions[name] = slices.AppendSeq(mentions[name], maps.Keys(body))
			}
		}
	}

	if !tested {
		return nil
	}

	reach(map[string]bool{"": true})

	for len(work) > 0 {
		name := work[len(work)-1]
		work = work[:len(work)-1]

		for _, word := range mentions[name] {
			reach(map[string]bool{word: true})
		}
	}

	return unreached(r.missingPaths(reached), mentions)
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
