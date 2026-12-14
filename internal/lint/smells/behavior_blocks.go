package smells

import (
	"crypto/sha256"
	"go/ast"
	"go/token"
	"go/types"
	"hash/fnv"
	"slices"
	"strings"
)

const (
	behaviorMinBlockStatements = 3
	behaviorMaxBlockStatements = 12
	behaviorMaxBlockSpan       = 16
	behaviorMinStructuredNodes = 15
	behaviorMinAdjacentNodes   = 9
	// behaviorMinSavedNodes is how much smaller each copy must get once the
	// block moves into a function and the copy only calls it.
	behaviorMinSavedNodes = 15
	// behaviorBaseCallNodes is the size of a call without its arguments.
	behaviorBaseCallNodes = 3
	// behaviorExitCheckNodes is the size of the if a caller needs around a
	// kept return, such as if err != nil.
	behaviorExitCheckNodes = 4
	// behaviorMaxPartnerBucket skips statements so common that sharing them
	// says nothing about two lists.
	behaviorMaxPartnerBucket = 64
)

// behaviorPackage extracts behavior clone candidates from one package. calls
// maps function keys to SSA behavior summaries, so blocks that call
// equivalent functions compare equal; memory maps them to the memory they
// touch, so independent statements may swap.
type behaviorPackage struct {
	pkg    *Package
	calls  map[string]behaviorSummary
	memory map[string]behaviorMemory
}

// behaviorBlockList is one statement list of a function: its body, a nested
// block, or a case.
type behaviorBlockList struct {
	pkg   *Package
	owner string
	decl  token.Pos
	stmts []behaviorStmt
	uses  map[types.Object][]token.Pos
	// deps[i] has bit d set when statement i+d+1 depends on statement i.
	deps []uint32
}

// behaviorKeyMode picks how a key writes holes: exact keys keep their
// values, coarse keys keep only the kind of value each holds.
type behaviorKeyMode int

const (
	behaviorExactKey behaviorKeyMode = iota
	behaviorCoarseKey
	behaviorKeyModes
)

type behaviorStmt struct {
	node   ast.Stmt
	tokens []behaviorToken
	keys   [behaviorKeyModes]uint64
	nodes  int
	// exit is the size of the largest return, break or continue inside: the
	// statement a caller keeps to act on the merged function's result.
	exit    int
	defers  bool
	effects behaviorEffects
	access  behaviorAccess
}

func (b behaviorPackage) blockLists() []*behaviorBlockList {
	lists := make([]*behaviorBlockList, 0)

	for _, fn := range b.pkg.ProductionFuncs {
		if fn.Body == nil || b.behaviorGenerated(fn) {
			continue
		}

		owner := fn.Name.Name
		typeKeys := &behaviorTypeEncoder{
			params:   make(map[*types.TypeParam]string),
			visiting: make(map[types.Type]bool),
		}

		if obj, ok := b.pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok {
			owner = behaviorFunctionName(obj)
			if signature, ok := obj.Type().(*types.Signature); ok {
				typeKeys = newBehaviorTypeEncoder(signature)
			}
		}

		escaped := behaviorEscapedVars(b.pkg.TypesInfo, fn)
		uses := behaviorUses(b.pkg.TypesInfo, fn)

		ast.Inspect(fn.Body, func(node ast.Node) bool {
			stmts := statementList(node)
			if len(stmts) == 0 {
				return true
			}

			list := &behaviorBlockList{
				pkg: b.pkg, owner: owner, decl: fn.Pos(), uses: uses,
				stmts: make([]behaviorStmt, len(stmts)),
			}
			for idx, stmt := range stmts {
				list.stmts[idx] = b.behaviorStatement(stmt, typeKeys, escaped)
			}

			lists = append(lists, list)

			return true
		})
	}

	return lists
}

func behaviorUses(info *types.Info, fn *ast.FuncDecl) map[types.Object][]token.Pos {
	uses := make(map[types.Object][]token.Pos)

	ast.Inspect(fn.Body, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok {
			obj := info.Uses[id]
			if _, label := obj.(*types.Label); label || behaviorNormalizableObject(obj) {
				uses[obj] = append(uses[obj], id.Pos())
			}
		}

		return true
	})

	return uses
}

func (b behaviorPackage) behaviorStatement(
	stmt ast.Stmt,
	typeKeys *behaviorTypeEncoder,
	escaped map[types.Object]struct{},
) behaviorStmt {
	encoder := &behaviorStmtEncoder{b: b, typeKeys: typeKeys}
	ast.Inspect(stmt, encoder.visit)

	result := behaviorStmt{
		node:    stmt,
		tokens:  encoder.finish(),
		nodes:   behaviorNodeCount(stmt),
		exit:    behaviorExitNodes(stmt),
		defers:  behaviorDefers(stmt),
		effects: b.blockBehaviorEffects([]ast.Stmt{stmt}),
		access:  b.statementAccess(stmt, escaped),
	}

	for mode := range behaviorKeyModes {
		renderer := newBehaviorRenderer(mode, behaviorInputPaths([]behaviorStmt{result}))
		renderer.tokens(result.tokens)

		hash := fnv.New64a()
		_, _ = hash.Write([]byte(renderer.text()))
		result.keys[mode] = hash.Sum64()
	}

	return result
}

// behaviorBlockCandidates finds blocks whose statements other statement
// lists share. Each list is compared with its partners, the lists that share
// one of its less common statements; statements a partner lacks may sit
// between the shared ones when they can move out of the block.
func behaviorBlockCandidates(lists []*behaviorBlockList) []behaviorCandidate {
	var partners [behaviorKeyModes][][]int
	for mode := range behaviorKeyModes {
		partners[mode] = behaviorPartners(lists, mode)
	}

	perList := make([][]behaviorCandidate, len(lists))

	behaviorParallel(len(lists), func(index int) {
		list := lists[index]
		seen := make(map[behaviorWindowKey]struct{})
		candidates := list.structuredCandidates()

		for mode := range behaviorKeyModes {
			for _, partner := range partners[mode][index] {
				members := list.sharedWith(lists[partner], partner == index, mode)
				candidates = append(candidates, list.windowCandidates(members, seen)...)
			}
		}

		perList[index] = candidates
	})

	return slices.Concat(perList...)
}

type behaviorStmtRef struct {
	list  int
	index int
}

func behaviorPartners(lists []*behaviorBlockList, mode behaviorKeyMode) [][]int {
	buckets := make(map[uint64][]behaviorStmtRef)

	for listIndex, list := range lists {
		for stmtIndex := range list.stmts {
			key := list.stmts[stmtIndex].keys[mode]
			buckets[key] = append(buckets[key], behaviorStmtRef{list: listIndex, index: stmtIndex})
		}
	}

	partners := make([]map[int]struct{}, len(lists))
	link := func(from, to int) {
		if partners[from] == nil {
			partners[from] = make(map[int]struct{})
		}

		partners[from][to] = struct{}{}
	}

	for _, refs := range buckets {
		if len(refs) > behaviorMaxPartnerBucket {
			continue
		}

		for idx, left := range refs {
			for _, right := range refs[idx+1:] {
				link(left.list, right.list)
				link(right.list, left.list)
			}
		}
	}

	sorted := make([][]int, len(lists))

	for idx, set := range partners {
		for partner := range set {
			sorted[idx] = append(sorted[idx], partner)
		}

		slices.Sort(sorted[idx])
	}

	return sorted
}

// sharedWith marks the statements whose key partner also has, at another
// place when partner is the list itself.
func (l *behaviorBlockList) sharedWith(
	partner *behaviorBlockList,
	self bool,
	mode behaviorKeyMode,
) []bool {
	counts := make(map[uint64]int, len(partner.stmts))
	for idx := range partner.stmts {
		counts[partner.stmts[idx].keys[mode]]++
	}

	shared := make([]bool, len(l.stmts))
	for idx := range l.stmts {
		count := counts[l.stmts[idx].keys[mode]]
		shared[idx] = count > 1 || count == 1 && !self
	}

	return shared
}

type behaviorWindowKey struct {
	start int
	mask  uint32
}

func (l *behaviorBlockList) windowCandidates(
	shared []bool,
	seen map[behaviorWindowKey]struct{},
) []behaviorCandidate {
	candidates := make([]behaviorCandidate, 0)

	for start := range l.stmts {
		if !shared[start] {
			continue
		}

		members := []int{start}
		mask := uint32(1)

		for end := start + 1; end < len(l.stmts) && end-start < behaviorMaxBlockSpan &&
			len(members) < behaviorMaxBlockStatements; end++ {
			if !shared[end] {
				continue
			}

			members = append(members, end)
			mask |= 1 << (end - start)

			key := behaviorWindowKey{start: start, mask: mask}
			if _, exists := seen[key]; exists || len(members) < behaviorMinBlockStatements {
				continue
			}

			seen[key] = struct{}{}

			if candidate, ok := l.window(members); ok {
				candidates = append(candidates, candidate)
			}
		}
	}

	return candidates
}

func (l *behaviorBlockList) structuredCandidates() []behaviorCandidate {
	candidates := make([]behaviorCandidate, 0)

	for idx := range l.stmts {
		minimumNodes := behaviorMinStructuredNodes
		if idx > 0 && behaviorStructuredStmt(l.stmts[idx-1].node) ||
			idx+1 < len(l.stmts) && behaviorStructuredStmt(l.stmts[idx+1].node) {
			minimumNodes = behaviorMinAdjacentNodes
		}

		if !behaviorStructuredStmt(l.stmts[idx].node) || l.stmts[idx].nodes < minimumNodes {
			continue
		}

		if candidate, ok := l.window([]int{idx}); ok {
			candidates = append(candidates, candidate)
		}
	}

	return candidates
}

// window returns the block of the member statements, in an order that does
// not depend on how independent statements were written. It fails when the
// members cannot move into one function, or the block is too small to save
// code once each copy only calls that function.
func (l *behaviorBlockList) window(members []int) (behaviorCandidate, bool) {
	if !l.extractable(members) {
		return behaviorCandidate{}, false
	}

	weight := 0
	effects := behaviorEffects(0)

	for _, member := range members {
		weight += l.stmts[member].nodes
		effects |= l.stmts[member].effects
	}

	exact := l.render(members, behaviorExactKey)

	// A single loop or branch too small to move into a function can still
	// merge with an exact copy next to it in the same function.
	small := weight-l.callCost(members, len(exact.inputs)) < behaviorMinSavedNodes
	if small && len(members) > 1 {
		return behaviorCandidate{}, false
	}

	first, last := members[0], members[len(members)-1]
	candidate := behaviorCandidate{
		pkg:     l.pkg,
		digest:  sha256.Sum256([]byte("block|" + exact.text())),
		name:    l.owner,
		pos:     l.stmts[first].node.Pos(),
		end:     l.stmts[last].node.End(),
		kind:    behaviorCandidateBlock,
		weight:  weight,
		effects: effects,
		decl:    l.decl,
		small:   small,
		inputs:  strings.Join(exact.inputs, ","),
	}

	if !small && !l.repeats(members, behaviorCoarseKey) {
		coarse := l.render(members, behaviorCoarseKey)
		candidate.coarse = sha256.Sum256([]byte("block|" + coarse.text()))
		candidate.holes = coarse.holes
	}

	return candidate, true
}

// extractable reports whether the members can move into one function that
// is worth writing.
func (l *behaviorBlockList) extractable(members []int) bool {
	first, last := members[0], members[len(members)-1]

	// A deferred call in a merged function would run when that function
	// returns, not when its caller does.
	if slices.ContainsFunc(members, func(member int) bool { return l.stmts[member].defers }) {
		return false
	}

	// A block that repeats one statement, or one run of statements, needs a
	// loop or a helper for that run, not a function for the whole block.
	if l.repeats(members, behaviorExactKey) {
		return false
	}

	// A check of what the statement before the block computed belongs with
	// that statement.
	if _, guard := l.stmts[first].node.(*ast.IfStmt); guard && first > 0 &&
		l.stmts[first].exit > 0 && l.dep(first-1, first) {
		return false
	}

	return !l.jumpedInto(members) && l.movable(first, last, members)
}

// jumpedInto reports whether a goto or labeled branch outside the members
// targets a label inside them.
func (l *behaviorBlockList) jumpedInto(members []int) bool {
	for _, member := range members {
		jumped := false

		ast.Inspect(l.stmts[member].node, func(node ast.Node) bool {
			if labeled, ok := node.(*ast.LabeledStmt); ok {
				jumped = jumped || l.usedOutside(l.pkg.TypesInfo.Defs[labeled.Label], members)
			}

			return !jumped
		})

		if jumped {
			return true
		}
	}

	return false
}

func (l *behaviorBlockList) usedOutside(obj types.Object, members []int) bool {
	return slices.ContainsFunc(l.uses[obj], func(pos token.Pos) bool {
		return !slices.ContainsFunc(members, func(member int) bool {
			node := l.stmts[member].node
			return node.Pos() <= pos && pos < node.End()
		})
	})
}

// callCost is the size of the code each copy keeps: the call with its
// arguments and results, and the check that returns when the block would.
func (l *behaviorBlockList) callCost(members []int, inputs int) int {
	exit := 0
	for _, member := range members {
		exit = max(exit, l.stmts[member].exit)
	}

	if exit > 0 {
		exit += behaviorExitCheckNodes
	}

	return behaviorBaseCallNodes + inputs + l.outputs(members) + exit
}

// repeats reports whether the members are one run of statements written two
// or more times.
func (l *behaviorBlockList) repeats(members []int, mode behaviorKeyMode) bool {
	for period := 1; period <= len(members)/2; period++ {
		if len(members)%period != 0 {
			continue
		}

		same := true
		for idx := period; idx < len(members) && same; idx++ {
			same = l.stmts[members[idx]].keys[mode] == l.stmts[members[idx-period]].keys[mode]
		}

		if same {
			return true
		}
	}

	return false
}

func (l *behaviorBlockList) dep(before, after int) bool {
	if l.deps == nil {
		l.deps = make([]uint32, len(l.stmts))
		for idx := range l.stmts {
			for next := idx + 1; next < len(l.stmts) && next-idx <= behaviorMaxBlockSpan; next++ {
				if l.stmts[idx].access.conflicts(l.stmts[next].access) {
					l.deps[idx] |= 1 << (next - idx - 1)
				}
			}
		}
	}

	return l.deps[before]&(1<<(after-before-1)) != 0
}

// movable reports whether every statement between first and last that is not
// a member can move before first or after last without crossing a statement
// it depends on, or that depends on it.
func (l *behaviorBlockList) movable(first, last int, members []int) bool {
	member := make([]bool, last-first+1)
	for _, idx := range members {
		member[idx-first] = true
	}

	before := l.movableGaps(first, last, member, behaviorMoveBefore)
	after := l.movableGaps(first, last, member, behaviorMoveAfter)

	for gap := first + 1; gap < last; gap++ {
		if !member[gap-first] && !before[gap-first] && !after[gap-first] {
			return false
		}
	}

	return true
}

// behaviorMoveBefore and behaviorMoveAfter are the steps of a statement moving
// out of a block, before its first or after its last statement.
const (
	behaviorMoveBefore = -1
	behaviorMoveAfter  = 1
)

// movableGaps marks the statements between first and last that are not
// members and can move out of the block, one step at a time. A statement moves
// when it does not depend on, nor is depended on by, any statement it passes
// that stays.
func (l *behaviorBlockList) movableGaps(first, last int, member []bool, step int) []bool {
	edge := first
	if step == behaviorMoveAfter {
		edge = last
	}

	movable := make([]bool, len(member))

	for offset := 1; offset < last-first; offset++ {
		gap := edge - step*offset
		if member[gap-first] {
			continue
		}

		movable[gap-first] = true

		for other := gap + step; other != edge+step; other += step {
			if (member[other-first] || !movable[other-first]) &&
				l.dep(min(gap, other), max(gap, other)) {
				movable[gap-first] = false
				break
			}
		}
	}

	return movable
}

// order sorts members by dependencies, placing independent statements by
// their key and then by position.
func (l *behaviorBlockList) order(members []int, mode behaviorKeyMode) []int {
	remaining := slices.Clone(members)
	ordered := make([]int, 0, len(members))

	for len(remaining) > 0 {
		pick := -1

		for idx, candidate := range remaining {
			ready := !slices.ContainsFunc(remaining[:idx], func(other int) bool {
				return l.dep(other, candidate)
			})
			if ready &&
				(pick < 0 || l.stmts[candidate].keys[mode] < l.stmts[remaining[pick]].keys[mode]) {
				pick = idx
			}
		}

		ordered = append(ordered, remaining[pick])
		remaining = slices.Delete(remaining, pick, pick+1)
	}

	return ordered
}

// behaviorInputPaths reports whether a block of these statements can take a
// field path as one input: no statement writes the path or uses its root
// variable whole, as a method call or &row does.
func behaviorInputPaths(stmts []behaviorStmt) func(behaviorPath) bool {
	whole := make(map[types.Object]struct{})

	for _, stmt := range stmts {
		for obj := range stmt.access.writes {
			whole[obj] = struct{}{}
		}

		for _, token := range stmt.tokens {
			if token.kind == behaviorTokenVar {
				whole[token.obj] = struct{}{}
			}
		}
	}

	return func(path behaviorPath) bool {
		_, used := whole[path.root]

		return !used && !slices.ContainsFunc(stmts, func(stmt behaviorStmt) bool {
			return slices.ContainsFunc(stmt.access.paths, path.overlaps)
		})
	}
}

func (l *behaviorBlockList) render(members []int, mode behaviorKeyMode) *behaviorRenderer {
	stmts := make([]behaviorStmt, len(members))
	for idx, member := range members {
		stmts[idx] = l.stmts[member]
	}

	renderer := newBehaviorRenderer(mode, behaviorInputPaths(stmts))

	for _, member := range l.order(members, mode) {
		renderer.tokens(l.stmts[member].tokens)
		renderer.end()
	}

	return renderer
}

// outputs counts the variables the members assign that code outside them
// reads, which a merged function would return.
func (l *behaviorBlockList) outputs(members []int) int {
	written := make(map[types.Object]struct{})

	for _, member := range members {
		for obj := range l.stmts[member].access.writes {
			written[obj] = struct{}{}
		}
	}

	count := 0

	for obj := range written {
		if l.usedOutside(obj, members) {
			count++
		}
	}

	return count
}

func behaviorExitNodes(stmt ast.Stmt) int {
	exit := 0

	ast.Inspect(stmt, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			exit = max(exit, behaviorNodeCount(node))
		case *ast.BranchStmt:
			exit = max(exit, 1)
		}

		return true
	})

	return exit
}

func behaviorDefers(stmt ast.Stmt) bool {
	defers := false

	ast.Inspect(stmt, func(node ast.Node) bool {
		_, isDefer := node.(*ast.DeferStmt)
		defers = defers || isDefer
		_, isFuncLit := node.(*ast.FuncLit)

		return !isFuncLit && !defers
	})

	return defers
}

func behaviorStructuredStmt(stmt ast.Stmt) bool {
	switch stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return true
	default:
		return false
	}
}

func behaviorNodeCount(node ast.Node) int {
	count := 0

	ast.Inspect(node, func(node ast.Node) bool {
		switch node.(type) {
		case nil, *ast.FuncLit:
			return false
		case *ast.ArrayType,
			*ast.ChanType,
			*ast.FuncType,
			*ast.InterfaceType,
			*ast.MapType,
			*ast.StructType:
			count++

			return false
		}

		count++

		return true
	})

	return count
}

func behaviorNormalizableObject(obj types.Object) bool {
	if _, ok := obj.(*types.Label); ok {
		return true
	}

	variable, ok := obj.(*types.Var)
	if !ok || variable.IsField() {
		return false
	}

	pkg := obj.Pkg()

	return pkg == nil || obj.Parent() != pkg.Scope()
}

func (b behaviorPackage) behaviorCanonicalObjectKey(
	obj types.Object,
	typeKeys *behaviorTypeEncoder,
) (string, bool) {
	switch obj := obj.(type) {
	case *types.Builtin:
		return "builtin:" + obj.Name(), true
	case *types.Const:
		return "const:" + obj.Val().ExactString() + ":" + typeKeys.typeKey(obj.Type()), true
	case *types.PkgName:
		return "package:" + obj.Imported().Path(), true
	case *types.Func:
		if summary, ok := b.calls[FuncObjectKey(obj)]; ok {
			return "function-behavior:" + summary.digest, true
		}

		return "function:" + typeKeys.objectKey(obj), true
	case *types.TypeName:
		return "type:" + typeKeys.typeKey(obj.Type()), true
	case *types.Var:
		return "variable:" + typeKeys.objectKey(obj), true
	case *types.Nil:
		return nilText, true
	default:
		return "", false
	}
}

func (b behaviorPackage) blockBehaviorEffects(stmts []ast.Stmt) behaviorEffects {
	var effects behaviorEffects

	for _, stmt := range stmts {
		ast.Inspect(stmt, func(node ast.Node) bool {
			nodeEffects, descend := b.behaviorEffectsForNode(node)
			effects |= nodeEffects

			return descend
		})
	}

	return effects
}

func (b behaviorPackage) behaviorEffectsForNode(node ast.Node) (behaviorEffects, bool) {
	switch node := node.(type) {
	case *ast.FuncLit:
		return 0, false
	case *ast.AssignStmt:
		if node.Tok.String() != ":=" && slices.ContainsFunc(node.Lhs, func(lhs ast.Expr) bool {
			return exprIsBehaviorWrite(b.pkg.TypesInfo, lhs)
		}) {
			return behaviorEffectWrite, true
		}
	case *ast.IncDecStmt:
		if exprIsBehaviorWrite(b.pkg.TypesInfo, node.X) {
			return behaviorEffectWrite, true
		}
	case *ast.CallExpr:
		return b.callBehaviorEffects(node), true
	default:
		return behaviorNonMutationEffects(node), true
	}

	return 0, true
}

func behaviorNonMutationEffects(node ast.Node) behaviorEffects {
	switch node := node.(type) {
	case *ast.CompositeLit:
		return behaviorEffectAllocate
	case *ast.GoStmt, *ast.SendStmt, *ast.SelectStmt:
		return behaviorEffectConcurrent
	case *ast.DeferStmt:
		return behaviorEffectDefer
	case *ast.UnaryExpr:
		if node.Op == token.ARROW {
			return behaviorEffectConcurrent
		}
	}

	return 0
}

func exprIsBehaviorWrite(info *types.Info, expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)

	return !ok || !behaviorNormalizableObject(info.ObjectOf(id))
}

func (b behaviorPackage) callBehaviorEffects(call *ast.CallExpr) behaviorEffects {
	if b.pkg.TypesInfo.Types[call.Fun].IsType() {
		return 0
	}

	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if builtin, ok := b.pkg.TypesInfo.ObjectOf(id).(*types.Builtin); ok {
			return behaviorBuiltinEffects(builtin.Name())
		}
	}

	if fn, _, ok := calledFunc(b.pkg.TypesInfo, call); ok {
		if summary, exists := b.calls[FuncObjectKey(fn)]; exists {
			return behaviorEffectCall | summary.effects
		}
	}

	return behaviorEffectCall
}
