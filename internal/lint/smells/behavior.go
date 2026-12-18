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
	// parametricMinStmts is the number of statements, nested ones included,
	// that a function body must exceed.
	parametricMinStmts = 5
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
	digest  [sha256.Size]byte
	name    string
	pos     token.Pos
	end     token.Pos
	kind    behaviorCandidateKind
	weight  int
	effects behaviorEffects
	// coarse and holes are set only for candidates large enough for
	// parametric_clone.
	coarse [sha256.Size]byte
	holes  *behaviorHoles
	// decl, inputs, loop and cost are set for blocks: the enclosing function,
	// the variables and fields the block reads from outside, whether the
	// block is one loop or branch, and what merging copies into one function
	// writes.
	decl   token.Pos
	inputs string
	loop   bool
	cost   behaviorBlockCost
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

// RunBehaviorRepo reports clones and returns the program for checks that
// also need the SSA of tests and of functions too small to be clone candidates.
func RunBehaviorRepo(pkgs []*Package) (map[*Package][]Finding, *ssa.Program) {
	pkgs = append([]*Package(nil), pkgs...)
	sort.Slice(pkgs, func(i, j int) bool {
		return pkgs[i].TypesPkg.Path() < pkgs[j].TypesPkg.Path()
	})

	program := buildBehaviorSSAPackages(pkgs)
	analysis := buildBehaviorSSAAnalysis(pkgs, program)
	allCandidateFunctions := make([]behaviorSSAFunction, 0)

	for _, pkg := range pkgs {
		allCandidateFunctions = append(allCandidateFunctions, analysis.candidates[pkg]...)
	}

	comparableSignatures := behaviorComparableSignatures(allCandidateFunctions)
	functions := make([][]behaviorCandidate, len(pkgs))
	lists := make([][]*behaviorBlockList, len(pkgs))
	// The shared SSA analysis is read-only here and each package reads only its
	// own AST, so packages run in parallel; per-index slots keep package order.
	behaviorParallel(len(pkgs), func(index int) {
		b := behaviorPackage{
			pkg:    pkgs[index],
			calls:  analysis.objectSummary,
			memory: analysis.objectMemory,
		}
		functions[index] = b.functionBehaviorCandidatesFrom(
			analysis.candidates[b.pkg],
			comparableSignatures,
			analysis,
		)
		lists[index] = b.blockLists()
	})

	blocks := behaviorBlockCandidates(slices.Concat(lists...))

	return reportBehaviorClones(append(slices.Concat(functions...), blocks...)), program
}

func behaviorParallel(count int, run func(index int)) {
	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range min(runtime.GOMAXPROCS(0), count) {
		wg.Go(func() {
			for {
				index := int(next.Add(1)) - 1
				if index >= count {
					return
				}

				run(index)
			}
		})
	}

	wg.Wait()
}

// reportBehaviorClones reports functions before blocks, exact copies before
// parametric ones and larger copies first, and skips a copy that overlaps one
// already reported.
func reportBehaviorClones(candidates []behaviorCandidate) map[*Package][]Finding {
	type pending struct {
		target        *behaviorCandidate
		kind, message string
	}

	reports := make([]pending, 0)
	for _, match := range exactBehaviorMatches(candidates) {
		reports = append(
			reports,
			pending{match.target, behaviorCloneKind, behaviorCloneMessage(match)},
		)
	}

	for _, group := range parametricGroups(candidates) {
		for _, finding := range parametricFindings(group) {
			reports = append(reports, pending{finding.target, parametricCloneKind, finding.message})
		}
	}

	sort.SliceStable(reports, func(i, j int) bool {
		left, right := reports[i].target, reports[j].target
		if left.kind != right.kind {
			return left.kind == behaviorCandidateFunction
		}

		if reports[i].kind != reports[j].kind {
			return reports[i].kind == behaviorCloneKind
		}

		return left.weight > right.weight
	})

	covered := make(map[*Package][]behaviorSpan)
	sinks := make(map[*Package]*findingSink)

	for _, report := range reports {
		pkg := report.target.pkg
		if behaviorSpanCovered(report.target, covered[pkg]) {
			continue
		}

		if sinks[pkg] == nil {
			sinks[pkg] = newFindingSink(pkg.FSet)
		}

		sinks[pkg].report(report.target.pos, report.kind, report.message)
		covered[pkg] = append(
			covered[pkg],
			behaviorSpan{start: report.target.pos, end: report.target.end},
		)
	}

	findings := make(map[*Package][]Finding, len(sinks))
	for pkg, sink := range sinks {
		findings[pkg] = sink.findings
	}

	return findings
}

func newBehaviorCandidate(candidate behaviorCandidate, key string) behaviorCandidate {
	candidate.digest = sha256.Sum256([]byte(key))

	return candidate
}

// behaviorBlocksApart reports whether two block copies are not reported:
// blocks of one function that read different inputs.
func behaviorBlocksApart(left, right *behaviorCandidate) bool {
	return left.kind == behaviorCandidateBlock && right.kind == behaviorCandidateBlock &&
		left.pkg == right.pkg && left.decl == right.decl && left.inputs != right.inputs
}

func exactBehaviorMatches(candidates []behaviorCandidate) []behaviorMatch {
	sourcesByDigest := make(map[[sha256.Size]byte]*behaviorSources)
	matches := make([]behaviorMatch, 0, min(len(candidates), behaviorMatchCapacity))

	for targetIndex := range candidates {
		target := &candidates[targetIndex]

		sources := sourcesByDigest[target.digest]
		if sources == nil {
			sources = newBehaviorSources()
			sourcesByDigest[target.digest] = sources
		}

		if selected := sources.matchingSource(candidates, *target); selected >= 0 &&
			!behaviorBlocksApart(&candidates[selected], target) {
			matches = append(matches, behaviorMatch{source: &candidates[selected], target: target})
		}

		sources.add(candidates, targetIndex)
	}

	copies := make(map[[sha256.Size]byte][]*behaviorCandidate)

	for _, match := range matches {
		for _, member := range []*behaviorCandidate{match.source, match.target} {
			if !slices.Contains(copies[member.digest], member) {
				copies[member.digest] = append(copies[member.digest], member)
			}
		}
	}

	return slices.DeleteFunc(matches, func(match behaviorMatch) bool {
		return !behaviorMergeSaves(copies[match.target.digest], 0)
	})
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
		if candidate.pos < span.end && span.start < candidate.end {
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
	index   map[string]int
	keys    []string
	labels  []string
	details []string
}

func (h *behaviorHoles) ref(key, label, detail, typeKey string) string {
	idx, ok := h.index[key]
	if !ok {
		idx = len(h.keys)
		h.index[key] = idx
		h.keys = append(h.keys, key)
		h.labels = append(h.labels, label)
		h.details = append(h.details, detail)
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

// behaviorValuesAt joins the values of holes, taken from a holes' labels or
// details.
func behaviorValuesAt(values []string, holes []int) string {
	picked := make([]string, len(holes))
	for idx, hole := range holes {
		picked[idx] = values[hole]
	}

	return strings.Join(picked, ", ")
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

	return e.holes.ref(
		key,
		"."+field.Name(),
		behaviorTypeName(typ)+"."+field.Name(),
		e.typeKeys.typeKey(field.Type()),
	)
}

func (e *behaviorSSAEncoder) holeRef(value ssa.Value, ref string) string {
	switch value := value.(type) {
	case *ssa.Const:
		if value.Value != nil && value.Value.Kind() != constant.Bool {
			return e.holes.ref(
				ref,
				value.Value.String(),
				value.Value.ExactString(),
				e.typeKeys.typeKey(value.Type()),
			)
		}
	case *ssa.Function:
		if value.Object() != nil {
			typeKey := e.typeKeys.typeKey(value.Signature) + e.typeArgsKey(value)

			return e.holes.ref(ref, value.Name(), behaviorQualifiedName(value.Object()), typeKey)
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
// merging it with a near copy removes code, not just a few statements.
func parametricCandidate(function behaviorSSAFunction, encoded behaviorSSAEncoding) bool {
	decl, ok := function.syntax.(*ast.FuncDecl)
	if !ok || !encoded.branches || behaviorNodeCount(decl.Body) < parametricMinNodes {
		return false
	}

	// The count includes the body block itself.
	return behaviorStatementCount(decl.Body)-1 > parametricMinStmts
}

type parametricFinding struct {
	target  *behaviorCandidate
	message string
}

// parametricGroups returns the candidates that share a coarse key, in
// candidate order. A member with the same
// hole values as an earlier one is an exact clone, which behavior_clone
// reports, so it is left out, as are blocks that overlap a member or read
// other inputs of the same function.
func parametricGroups(candidates []behaviorCandidate) [][]*behaviorCandidate {
	byKey := make(map[[sha256.Size]byte]int)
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

			return cost == 0 || behaviorBlocksApart(member, candidate) ||
				member.pkg == candidate.pkg && member.pos < candidate.end &&
					candidate.pos < member.end
		}) {
			groups[group] = append(groups[group], candidate)
		}
	}

	groups = slices.DeleteFunc(groups, func(group []*behaviorCandidate) bool {
		return len(group) < behaviorMinimumCloneCount
	})

	return groups
}

// parametricFindings reports each later copy of a group: a family when every
// copy differs from the first in the same one value, else a pair with the
// first earlier copy that differs in at most two values.
func parametricFindings(group []*behaviorCandidate) []parametricFinding {
	findings := make([]parametricFinding, 0)

	if hole, ok := parametricFamilyHole(group); ok {
		names := make([]string, len(group))
		values := make([]string, len(group))

		for idx, member := range group {
			names[idx] = parametricMemberText(member)
			values[idx] = member.holes.labels[hole]
		}

		if len(slices.Compact(slices.Sorted(slices.Values(values)))) < len(values) {
			for idx, member := range group {
				values[idx] = member.holes.details[hole]
			}
		}

		message := fmt.Sprintf(
			"%s %s differ only in one value: %s",
			parametricNoun(group[0]),
			strings.Join(names, ", "),
			strings.Join(values, ", "),
		)
		if behaviorMergeSaves(group, 1) {
			for _, member := range group[1:] {
				findings = append(findings, parametricFinding{target: member, message: message})
			}
		}

		return findings
	}

	for targetIdx, target := range group {
		for _, source := range group[:targetIdx] {
			holes, cost := source.holes.differences(target.holes)
			if cost > parametricMaxCost ||
				!behaviorMergeSaves([]*behaviorCandidate{source, target}, len(holes)) {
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

// behaviorMergeSaves reports whether merging the copies, which differ in holes
// values, into one function saves statements; that function is as long as
// the shortest copy. Merging functions removes all but one, and exact copies of a
// loop or branch in one function merge into one loop instead.
func behaviorMergeSaves(copies []*behaviorCandidate, holes int) bool {
	cost := copies[0].cost
	loops := holes == 0

	for _, member := range copies {
		if member.kind != behaviorCandidateBlock {
			return true
		}

		loops = loops && member.loop && member.pkg == copies[0].pkg &&
			member.decl == copies[0].decl
		cost.stmts = min(cost.stmts, member.cost.stmts)
	}

	return loops || cost.saves(len(copies))
}

func parametricNoun(candidate *behaviorCandidate) string {
	if candidate.kind == behaviorCandidateBlock {
		return "blocks in"
	}

	return "functions"
}

func parametricMemberText(candidate *behaviorCandidate) string {
	if candidate.kind == behaviorCandidateBlock {
		return fmt.Sprintf("%q at %s", candidate.name, behaviorPositionText(candidate))
	}

	return fmt.Sprintf("%q", candidate.name)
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

	targetValues := behaviorValuesAt(target.holes.labels, holes)
	sourceValues := behaviorValuesAt(source.holes.labels, holes)

	if targetValues == sourceValues {
		targetValues = behaviorValuesAt(target.holes.details, holes)
		sourceValues = behaviorValuesAt(source.holes.details, holes)
	}

	if target.kind == behaviorCandidateBlock {
		return fmt.Sprintf(
			"block in %q repeats the block in %q %s except it uses %s where that block uses %s",
			target.name,
			source.name,
			where,
			targetValues,
			sourceValues,
		)
	}

	return fmt.Sprintf(
		"function %q repeats %q %s except it uses %s where %q uses %s",
		target.name,
		source.name,
		where,
		targetValues,
		source.name,
		sourceValues,
	)
}

func (b behaviorPackage) behaviorGenerated(node ast.Node) bool {
	for _, file := range b.pkg.ProductionFiles {
		if file.Pos() <= node.Pos() && node.End() <= file.End() {
			return ast.IsGenerated(file)
		}
	}

	return false
}

func (b behaviorPackage) behaviorAutoSuppressedClosures() map[*ast.FuncLit]struct{} {
	suppressed := make(map[*ast.FuncLit]struct{})

	for _, file := range b.pkg.ProductionFiles {
		if ast.IsGenerated(file) {
			continue
		}

		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			lit, ok := node.(*ast.FuncLit)
			if !ok {
				return true
			}

			if behaviorDeferredCleanupClosure(b.pkg.TypesInfo, lit, stack) ||
				behaviorSortComparatorClosure(b.pkg.TypesInfo, lit, stack) {
				suppressed[lit] = struct{}{}
			}

			return true
		})
	}

	return suppressed
}

func behaviorDeferredCleanupClosure(info *types.Info, lit *ast.FuncLit, stack []ast.Node) bool {
	if len(stack) < 2 || len(lit.Body.List) != 1 {
		return false
	}

	call, ok := stack[len(stack)-1].(*ast.CallExpr)
	if !ok || ast.Unparen(call.Fun) != lit {
		return false
	}

	deferStmt, ok := stack[len(stack)-2].(*ast.DeferStmt)
	if !ok || deferStmt.Call != call {
		return false
	}

	switch stmt := lit.Body.List[0].(type) {
	case *ast.ExprStmt:
		cleanup, ok := ast.Unparen(stmt.X).(*ast.CallExpr)

		return ok && behaviorCleanupCall(info, cleanup)
	case *ast.AssignStmt:
		return behaviorCleanupErrorAssignment(info, stmt)
	default:
		return false
	}
}

func behaviorCleanupCall(info *types.Info, call *ast.CallExpr) bool {
	fn, _, ok := calledFunc(info, call)
	if !ok {
		return false
	}

	switch fn.Name() {
	case "Cancel", "Close", "Release", "Stop", "Unlock":
		return true
	default:
		return false
	}
}

func behaviorCleanupErrorAssignment(info *types.Info, stmt *ast.AssignStmt) bool {
	if stmt.Tok != token.ASSIGN || len(stmt.Lhs) != 1 || len(stmt.Rhs) != 1 {
		return false
	}

	lhs, ok := ast.Unparen(stmt.Lhs[0]).(*ast.Ident)
	if !ok {
		return false
	}

	call, ok := ast.Unparen(stmt.Rhs[0]).(*ast.CallExpr)
	if !ok {
		return false
	}

	if lhs.Name == "_" {
		return behaviorCleanupCall(info, call)
	}

	return behaviorCleanupJoinAssignment(info, lhs, call)
}

func behaviorCleanupJoinAssignment(info *types.Info, lhs *ast.Ident, call *ast.CallExpr) bool {
	if !isPackageFuncCall(info, call, errorsPkgPath, "Join") {
		return false
	}

	lhsObject := info.ObjectOf(lhs)
	hasAccumulator := false
	hasCleanup := false

	for _, arg := range call.Args {
		ast.Inspect(arg, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.Ident:
				hasAccumulator = hasAccumulator || info.ObjectOf(node) == lhsObject
			case *ast.CallExpr:
				hasCleanup = hasCleanup || behaviorCleanupCall(info, node)
			}

			return true
		})
	}

	return lhsObject != nil && hasAccumulator && hasCleanup
}

func behaviorSortComparatorClosure(info *types.Info, lit *ast.FuncLit, stack []ast.Node) bool {
	if len(stack) == 0 || len(lit.Body.List) != 1 {
		return false
	}

	ret, ok := lit.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}

	comparison, ok := ast.Unparen(ret.Results[0]).(*ast.BinaryExpr)
	if !ok || !slices.Contains(
		[]token.Token{token.LSS, token.GTR, token.LEQ, token.GEQ},
		comparison.Op,
	) {
		return false
	}

	call, ok := stack[len(stack)-1].(*ast.CallExpr)
	if !ok || !behaviorCallHasArg(call, lit) {
		return false
	}

	return isPackageFuncCall(info, call, "sort", "Slice") ||
		isPackageFuncCall(info, call, "sort", "SliceStable")
}

func behaviorCallHasArg(call *ast.CallExpr, target ast.Expr) bool {
	for _, arg := range call.Args {
		if ast.Unparen(arg) == target {
			return true
		}
	}

	return false
}

func behaviorInterfaces(pkgs []*Package) []*types.Interface {
	seen := make(map[*types.Interface]struct{})
	interfaces := make([]*types.Interface, 0)

	add := func(typ types.Type) {
		if typ == nil {
			return
		}

		iface, ok := types.Unalias(typ).Underlying().(*types.Interface)
		if !ok || !iface.IsMethodSet() {
			return
		}

		iface.Complete()

		if _, exists := seen[iface]; exists {
			return
		}

		seen[iface] = struct{}{}
		interfaces = append(interfaces, iface)
	}

	for _, pkg := range pkgs {
		for _, spec := range pkg.ProductionTypes {
			if obj := pkg.TypesInfo.Defs[spec.Name]; obj != nil {
				add(obj.Type())
			}
		}

		for _, value := range pkg.TypesInfo.Types {
			add(value.Type)
		}
	}

	return interfaces
}

func behaviorInterfaceForwarder(
	info *types.Info,
	function behaviorSSAFunction,
	interfaces []*types.Interface,
) bool {
	decl, ok := function.syntax.(*ast.FuncDecl)
	if !ok || function.obj == nil || len(decl.Body.List) != 1 {
		return false
	}

	sig, ok := function.obj.Type().(*types.Signature)
	if !ok || sig.Recv() == nil || !behaviorMethodRequiredByInterface(
		function.obj,
		sig.Recv().Type(),
		interfaces,
	) {
		return false
	}

	_, ok = forwardedBodyCall(info, decl, function.obj)

	return ok
}

func behaviorMethodRequiredByInterface(
	method *types.Func,
	receiver types.Type,
	interfaces []*types.Interface,
) bool {
	for _, iface := range interfaces {
		if !types.Implements(receiver, iface) {
			continue
		}

		for ifaceMethod := range iface.Methods() {
			if ifaceMethod.Name() == method.Name() {
				return true
			}
		}
	}

	return false
}

func behaviorQualifiedName(obj types.Object) string {
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		return "(" + behaviorTypeName(fn.Signature().Recv().Type()) + ")." + fn.Name()
	}

	if obj.Pkg() == nil {
		return obj.Name()
	}

	return obj.Pkg().Name() + "." + obj.Name()
}

func behaviorTypeName(typ types.Type) string {
	return types.TypeString(typ, (*types.Package).Name)
}
