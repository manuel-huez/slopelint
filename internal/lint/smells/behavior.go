package smells

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/tools/go/ssa"
)

const (
	behaviorCloneKind     = "behavior_clone"
	behaviorEffectCount   = 7
	behaviorMatchCapacity = 1024
	parametricFieldPrefix = "field:"
	parametricCloneKind   = "parametric_clone"
	parametricMaxCost     = 2
	parametricMinFamily   = 3
	parametricMinNodes    = 30
	parametricMinLines    = 5
)

type behaviorCandidateKind uint8

const (
	behaviorCandidateFunction behaviorCandidateKind = iota + 1
	behaviorCandidateBlock
)

type behaviorEffects uint16

const (
	behaviorEffectRead behaviorEffects = 1 << iota
	behaviorEffectWrite
	behaviorEffectCall
	behaviorEffectAllocate
	behaviorEffectPanic
	behaviorEffectDefer
	behaviorEffectConcurrent
)

type behaviorCandidate struct {
	pkg     *Package
	key     string
	digest  [sha256.Size]byte
	name    string
	pos     token.Pos
	end     token.Pos
	kind    behaviorCandidateKind
	weight  int
	effects behaviorEffects
	// coarse and holes are set only for functions large enough for
	// parametric_clone.
	coarse string
	holes  *behaviorHoles
}

type behaviorMatch struct {
	source *behaviorCandidate
	target *behaviorCandidate
}

type behaviorSpan struct {
	start token.Pos
	end   token.Pos
}

type behaviorSources struct {
	first         int
	secondPackage int
	firstPackage  *Package
	byPackage     map[*Package]behaviorPackageSources
}

type behaviorPackageSources struct {
	minimumEnd   int
	maximumStart int
}

// RunBehaviorRepo reports behavior clones across every supplied package.
func RunBehaviorRepo(pkgs []*Package) map[*Package][]Finding {
	pkgs = append([]*Package(nil), pkgs...)
	sort.Slice(pkgs, func(i, j int) bool {
		return pkgs[i].TypesPkg.Path() < pkgs[j].TypesPkg.Path()
	})

	analysis := buildBehaviorSSAAnalysis(pkgs)
	allCandidateFunctions := make([]behaviorSSAFunction, 0)

	for _, pkg := range pkgs {
		allCandidateFunctions = append(allCandidateFunctions, analysis.candidates[pkg]...)
	}

	comparableSignatures := behaviorComparableSignatures(allCandidateFunctions)
	perPackage := make([][]behaviorCandidate, len(pkgs))
	// Candidate encoding dominates repo runs. The shared SSA analysis is read-only
	// here and block renaming touches only its own package AST, so packages run in
	// parallel; per-index slots keep the sorted package order of the serial loop.
	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range min(runtime.GOMAXPROCS(0), len(pkgs)) {
		wg.Go(func() {
			for {
				index := int(next.Add(1)) - 1
				if index >= len(pkgs) {
					return
				}

				b := behaviorPackage{pkg: pkgs[index], calls: analysis.objectSummary}
				perPackage[index] = b.candidates(comparableSignatures, analysis)
			}
		})
	}

	wg.Wait()

	return reportBehaviorClones(slices.Concat(perPackage...))
}

func (b behaviorPackage) candidates(
	comparableSignatures map[string]struct{},
	analysis *behaviorSSAAnalysis,
) []behaviorCandidate {
	return append(
		b.functionBehaviorCandidatesFrom(
			analysis.candidates[b.pkg],
			comparableSignatures,
			analysis,
		),
		b.blockBehaviorCandidates()...,
	)
}

// reportBehaviorClones reports each match once per target package, skipping
// targets inside a span an earlier, stronger match already reported.
func reportBehaviorClones(candidates []behaviorCandidate) map[*Package][]Finding {
	covered := make(map[*Package][]behaviorSpan)
	sinks := make(map[*Package]*findingSink)
	sinkFor := func(pkg *Package) *findingSink {
		if sinks[pkg] == nil {
			sinks[pkg] = newFindingSink(pkg.FSet)
		}

		return sinks[pkg]
	}

	for _, match := range exactBehaviorMatches(candidates) {
		pkg := match.target.pkg
		if behaviorSpanCovered(match.target, covered[pkg]) {
			continue
		}

		sinkFor(pkg).report(match.target.pos, behaviorCloneKind, behaviorCloneMessage(match))
		covered[pkg] = append(
			covered[pkg],
			behaviorSpan{start: match.target.pos, end: match.target.end},
		)
	}

	for _, group := range parametricGroups(candidates) {
		for _, finding := range parametricFindings(group) {
			pkg := finding.target.pkg
			if behaviorSpanCovered(finding.target, covered[pkg]) {
				continue
			}

			sinkFor(pkg).report(finding.target.pos, parametricCloneKind, finding.message)
		}
	}

	findings := make(map[*Package][]Finding, len(sinks))
	for pkg, sink := range sinks {
		findings[pkg] = sink.findings
	}

	return findings
}

func newBehaviorCandidate(candidate behaviorCandidate) behaviorCandidate {
	candidate.digest = sha256.Sum256([]byte(candidate.key))

	return candidate
}

func exactBehaviorMatches(candidates []behaviorCandidate) []behaviorMatch {
	firstByDigest := make(map[[sha256.Size]byte]int, len(candidates))
	sourcesByDigest := make(map[[sha256.Size]byte]*behaviorSources)
	collisionsByDigest := make(map[[sha256.Size]byte]map[string]*behaviorSources)
	matches := make([]behaviorMatch, 0, min(len(candidates), behaviorMatchCapacity))

	for targetIndex, target := range candidates {
		firstIndex, exists := firstByDigest[target.digest]
		if !exists {
			firstByDigest[target.digest] = targetIndex
			continue
		}

		sources := behaviorSourcesForCandidate(
			candidates,
			firstIndex,
			target,
			sourcesByDigest,
			collisionsByDigest,
		)

		selectedSource := sources.matchingSource(candidates, target)
		if selectedSource >= 0 {
			matches = append(matches, behaviorMatch{
				source: &candidates[selectedSource],
				target: &candidates[targetIndex],
			})
		}

		sources.add(candidates, targetIndex)
	}

	sort.Slice(matches, func(i, j int) bool {
		leftFunctions := matches[i].source.kind == behaviorCandidateFunction &&
			matches[i].target.kind == behaviorCandidateFunction

		rightFunctions := matches[j].source.kind == behaviorCandidateFunction &&
			matches[j].target.kind == behaviorCandidateFunction
		if leftFunctions != rightFunctions {
			return leftFunctions
		}

		if matches[i].target.weight != matches[j].target.weight {
			return matches[i].target.weight > matches[j].target.weight
		}

		return matches[i].target.pos < matches[j].target.pos
	})

	return matches
}

func behaviorSourcesForCandidate(
	candidates []behaviorCandidate,
	firstIndex int,
	target behaviorCandidate,
	sourcesByDigest map[[sha256.Size]byte]*behaviorSources,
	collisionsByDigest map[[sha256.Size]byte]map[string]*behaviorSources,
) *behaviorSources {
	if collisions := collisionsByDigest[target.digest]; collisions != nil {
		if sources := collisions[target.key]; sources != nil {
			return sources
		}

		sources := newBehaviorSources()
		collisions[target.key] = sources

		return sources
	}

	first := candidates[firstIndex]
	if first.key == target.key {
		sources := sourcesByDigest[target.digest]
		if sources == nil {
			sources = newBehaviorSources()
			sources.add(candidates, firstIndex)
			sourcesByDigest[target.digest] = sources
		}

		return sources
	}

	collisions := map[string]*behaviorSources{
		first.key: sourcesByDigest[target.digest],
	}
	if collisions[first.key] == nil {
		collisions[first.key] = newBehaviorSources()
		collisions[first.key].add(candidates, firstIndex)
	}

	sources := newBehaviorSources()
	collisions[target.key] = sources
	collisionsByDigest[target.digest] = collisions
	delete(sourcesByDigest, target.digest)

	return sources
}

func newBehaviorSources() *behaviorSources {
	return &behaviorSources{
		first:         -1,
		secondPackage: -1,
		byPackage:     make(map[*Package]behaviorPackageSources),
	}
}

func (s *behaviorSources) matchingSource(
	candidates []behaviorCandidate,
	target behaviorCandidate,
) int {
	if local, ok := s.byPackage[target.pkg]; ok {
		if local.minimumEnd >= 0 && candidates[local.minimumEnd].end < target.pos {
			return local.minimumEnd
		}

		if local.maximumStart >= 0 && candidates[local.maximumStart].pos > target.end {
			return local.maximumStart
		}
	}

	if s.first >= 0 && s.firstPackage != target.pkg {
		return s.first
	}

	if s.secondPackage >= 0 {
		return s.secondPackage
	}

	return -1
}

func (s *behaviorSources) add(candidates []behaviorCandidate, index int) {
	candidate := candidates[index]
	if s.first < 0 {
		s.first = index
		s.firstPackage = candidate.pkg
	} else if s.secondPackage < 0 && candidate.pkg != s.firstPackage {
		s.secondPackage = index
	}

	local, ok := s.byPackage[candidate.pkg]
	if !ok {
		s.byPackage[candidate.pkg] = behaviorPackageSources{
			minimumEnd:   index,
			maximumStart: index,
		}

		return
	}

	if candidate.end < candidates[local.minimumEnd].end {
		local.minimumEnd = index
	}

	if candidate.pos > candidates[local.maximumStart].pos {
		local.maximumStart = index
	}

	s.byPackage[candidate.pkg] = local
}

func behaviorSpanCovered(candidate *behaviorCandidate, covered []behaviorSpan) bool {
	for _, span := range covered {
		if candidate.pos >= span.start && candidate.end <= span.end {
			return true
		}
	}

	return false
}

func behaviorCloneMessage(match behaviorMatch) string {
	effects := match.target.effects.String()
	if match.target.kind == behaviorCandidateFunction &&
		match.source.kind == behaviorCandidateFunction {
		if match.source.pkg != match.target.pkg {
			return fmt.Sprintf(
				"function %q has same supported behavior as %q in package %q at %s (effects: %s)",
				match.target.name,
				match.source.name,
				match.source.pkg.TypesPkg.Path(),
				behaviorPositionText(match.source),
				effects,
			)
		}

		return fmt.Sprintf(
			"function %q has same supported behavior as %q (effects: %s)",
			match.target.name,
			match.source.name,
			effects,
		)
	}

	if match.source.pkg != match.target.pkg {
		return fmt.Sprintf(
			"behavior block in %q duplicates block in %q in package %q at %s (effects: %s)",
			match.target.name,
			match.source.name,
			match.source.pkg.TypesPkg.Path(),
			behaviorPositionText(match.source),
			effects,
		)
	}

	return fmt.Sprintf(
		"behavior block in %q duplicates block in %q at %s (effects: %s)",
		match.target.name,
		match.source.name,
		behaviorPositionText(match.source),
		effects,
	)
}

func behaviorPositionText(candidate *behaviorCandidate) string {
	position := candidate.pkg.FSet.Position(candidate.pos)
	if !position.IsValid() {
		return unknownPos
	}

	return fmt.Sprintf("%s:%d", filepath.Base(position.Filename), position.Line)
}

func (effects behaviorEffects) String() string {
	labels := make([]string, 0, behaviorEffectCount)

	for _, item := range []struct {
		flag  behaviorEffects
		label string
	}{
		{flag: behaviorEffectRead, label: "reads"},
		{flag: behaviorEffectWrite, label: "writes"},
		{flag: behaviorEffectCall, label: "calls"},
		{flag: behaviorEffectAllocate, label: "allocates"},
		{flag: behaviorEffectPanic, label: "may panic"},
		{flag: behaviorEffectDefer, label: "defers"},
		{flag: behaviorEffectConcurrent, label: "concurrent"},
	} {
		if effects&item.flag != 0 {
			labels = append(labels, item.label)
		}
	}

	if len(labels) == 0 {
		return "none"
	}

	return strings.Join(labels, ", ")
}

type behaviorHoles struct {
	index  map[string]int
	keys   []string
	labels []string
}

func (h *behaviorHoles) ref(key, label, typeKey string) string {
	idx, ok := h.index[key]
	if !ok {
		idx = len(h.keys)
		h.index[key] = idx
		h.keys = append(h.keys, key)
		h.labels = append(h.labels, label)
	}

	return "h" + strconv.Itoa(idx) + ":" + typeKey
}

// differences returns the holes whose values differ, and the cost of passing
// them as parameters: a field costs two, since callers pass a pointer or an
// accessor. Both keys share a coarse key, so they have the same holes.
func (h *behaviorHoles) differences(other *behaviorHoles) ([]int, int) {
	holes := make([]int, 0, parametricMaxCost)
	cost := 0

	for idx, key := range h.keys {
		if other.keys[idx] != key {
			holes = append(holes, idx)
			cost++

			if strings.HasPrefix(key, parametricFieldPrefix) {
				cost++
			}
		}
	}

	return holes, cost
}

func (h *behaviorHoles) labelsAt(holes []int) string {
	labels := make([]string, len(holes))
	for idx, hole := range holes {
		labels[idx] = h.labels[hole]
	}

	return strings.Join(labels, ", ")
}

func (e *behaviorSSAEncoder) fieldRef(typ types.Type, index int) string {
	if ptr, ok := typ.Underlying().(*types.Pointer); ok {
		typ = ptr.Elem()
	}

	fields, ok := typ.Underlying().(*types.Struct)
	if e.holes == nil || !ok {
		return strconv.Itoa(index)
	}

	field := fields.Field(index)
	key := parametricFieldPrefix + e.typeKeys.typeKey(typ) + "." + field.Name()

	return e.holes.ref(key, "."+field.Name(), e.typeKeys.typeKey(field.Type()))
}

func (e *behaviorSSAEncoder) holeRef(value ssa.Value, ref string) string {
	switch value := value.(type) {
	case *ssa.Const:
		if value.Value != nil && value.Value.Kind() != constant.Bool {
			return e.holes.ref(ref, value.Value.String(), e.typeKeys.typeKey(value.Type()))
		}
	case *ssa.Function:
		if value.Object() != nil {
			typeKey := e.typeKeys.typeKey(value.Signature) + e.typeArgsKey(value)

			return e.holes.ref(ref, value.Name(), typeKey)
		}
	}

	return ref
}

// typeArgsKey keeps the type arguments of a generic instance, so calls that
// differ only in type arguments never match.
func (e *behaviorSSAEncoder) typeArgsKey(fn *ssa.Function) string {
	var key strings.Builder
	for _, arg := range fn.TypeArgs() {
		key.WriteString("," + e.typeKeys.typeKey(arg))
	}

	return key.String()
}

// parametricCandidate reports whether a declared function is large enough that
// merging it with a near copy removes code, not just a few lines.
func parametricCandidate(function behaviorSSAFunction, encoded behaviorSSAEncoding) bool {
	decl, ok := function.syntax.(*ast.FuncDecl)
	if !ok || !encoded.branches || behaviorNodeCount(decl.Body) < parametricMinNodes {
		return false
	}

	fset := function.fn.Prog.Fset
	lines := fset.Position(decl.Body.Rbrace).Line - fset.Position(decl.Body.Lbrace).Line

	return lines > parametricMinLines
}

type parametricFinding struct {
	target  *behaviorCandidate
	message string
}

// parametricGroups returns the functions that share a coarse key, in candidate
// order. A member with the same hole values as an earlier one is an exact clone,
// which behavior_clone reports, so it is left out.
func parametricGroups(candidates []behaviorCandidate) [][]*behaviorCandidate {
	byKey := make(map[string]int)
	groups := make([][]*behaviorCandidate, 0)

	for idx := range candidates {
		candidate := &candidates[idx]
		if candidate.holes == nil {
			continue
		}

		group, exists := byKey[candidate.coarse]
		if !exists {
			byKey[candidate.coarse] = len(groups)
			groups = append(groups, []*behaviorCandidate{candidate})

			continue
		}

		if !slices.ContainsFunc(groups[group], func(member *behaviorCandidate) bool {
			_, cost := member.holes.differences(candidate.holes)

			return cost == 0
		}) {
			groups[group] = append(groups[group], candidate)
		}
	}

	return slices.DeleteFunc(groups, func(group []*behaviorCandidate) bool {
		return len(group) < behaviorMinimumCloneCount
	})
}

func parametricFindings(group []*behaviorCandidate) []parametricFinding {
	if hole, ok := parametricFamilyHole(group); ok {
		names := make([]string, len(group))
		values := make([]string, len(group))

		for idx, member := range group {
			names[idx] = fmt.Sprintf("%q", member.name)
			values[idx] = member.holes.labelsAt([]int{hole})
		}

		return []parametricFinding{{
			target: group[0],
			message: fmt.Sprintf(
				"functions %s differ only in one value: %s",
				strings.Join(names, ", "),
				strings.Join(values, ", "),
			),
		}}
	}

	findings := make([]parametricFinding, 0)

	for targetIdx, target := range group {
		for _, source := range group[:targetIdx] {
			holes, cost := source.holes.differences(target.holes)
			if cost > parametricMaxCost {
				continue
			}

			findings = append(findings, parametricFinding{
				target:  target,
				message: parametricPairMessage(source, target, holes),
			})

			break
		}
	}

	return findings
}

func parametricFamilyHole(group []*behaviorCandidate) (int, bool) {
	if len(group) < parametricMinFamily {
		return 0, false
	}

	first, _ := group[0].holes.differences(group[1].holes)
	for _, member := range group[1:] {
		if holes, _ := group[0].holes.differences(member.holes); len(holes) != 1 ||
			len(first) != 1 || holes[0] != first[0] {
			return 0, false
		}
	}

	return first[0], true
}

func parametricPairMessage(source, target *behaviorCandidate, holes []int) string {
	where := behaviorPositionText(source)
	if source.pkg != target.pkg {
		where = fmt.Sprintf("in package %q at %s", source.pkg.TypesPkg.Path(), where)
	} else {
		where = "at " + where
	}

	return fmt.Sprintf(
		"function %q repeats %q %s except it uses %s where %q uses %s",
		target.name,
		source.name,
		where,
		target.holes.labelsAt(holes),
		source.name,
		source.holes.labelsAt(holes),
	)
}
