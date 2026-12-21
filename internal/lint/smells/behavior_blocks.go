package smells

import (
	"crypto/sha256"
	"go/ast"
	"go/token"
	"go/types"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/sharing"
)

const (
	behaviorMinBlockStatements = 3
	behaviorMaxBlockStatements = 12
	behaviorMaxBlockSpan       = 16
	behaviorMinStructuredNodes = 15
	behaviorMinAdjacentNodes   = 9
	// behaviorMinSavedStatements is how many statements merging the copies
	// into one function must save, after the function and the calls are
	// written.
	behaviorMinSavedStatements = 1
	// behaviorExitCheckStmts is an if and its return around a call that
	// exits.
	behaviorExitCheckStmts = 2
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
	pkg     *Package
	owner   string
	decl    *ast.FuncDecl
	stmts   []behaviorStmt
	uses    map[types.Object][]token.Pos
	escaped map[types.Object]struct{}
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
	firstLine, lastLine int
	node                ast.Stmt
	tokens              []behaviorToken
	shape               uint64
	keys                [behaviorKeyModes]uint64
	nodes               int
	// stmts counts this statement and every statement nested in it.
	stmts int
	// exits is set when a return, break or continue inside would need a
	// check around the call to the merged function.
	exits   bool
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
				pkg: b.pkg, owner: owner, decl: fn, uses: uses, escaped: escaped,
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
	encoder.pending.WriteString(typeKeys.bounds)
	ast.Inspect(stmt, encoder.visit)

	hash := fnv.New64a()
	_, _ = hash.Write([]byte(encoder.shape.String()))
	file := b.pkg.FSet.File(stmt.Pos())
	result := behaviorStmt{
		firstLine: file.PositionFor(stmt.Pos(), false).Line,
		lastLine:  file.PositionFor(stmt.End()-1, false).Line,
		node:      stmt,
		tokens:    encoder.finish(),
		shape:     hash.Sum64(),
		nodes:     behaviorNodeCount(stmt),
		stmts:     behaviorStatementCount(stmt),
		exits:     behaviorExits(stmt, behaviorBranchTargets{}),
		defers:    behaviorDefers(stmt),
		effects:   b.blockBehaviorEffects([]ast.Stmt{stmt}),
		access:    b.statementAccess(stmt, escaped),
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

func behaviorPartners(lists []*behaviorBlockList, mode behaviorKeyMode) [][]int {
	buckets := make(map[uint64][]int)

	for listIndex, list := range lists {
		for stmtIndex := range list.stmts {
			key := list.stmts[stmtIndex].keys[mode]
			buckets[key] = append(buckets[key], listIndex)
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
				link(left, right)
				link(right, left)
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
// members cannot move into one function, or a call would not be shorter than
// the block.
func (l *behaviorBlockList) window(members []int) (behaviorCandidate, bool) {
	if !l.extractable(members) {
		return behaviorCandidate{}, false
	}

	first, last := members[0], members[len(members)-1]
	exact := l.render(members, behaviorExactKey)
	cost := l.blockCost(members)
	weight := 0
	effects := behaviorEffects(0)

	for _, idx := range members {
		weight += l.stmts[idx].nodes
		effects |= l.stmts[idx].effects
	}

	// A single loop or branch that its call would not shorten can still
	// merge with an exact copy next to it in the same function.
	shrinks := cost.stmts > cost.keptPerCopy()
	if !shrinks && len(members) > 1 {
		return behaviorCandidate{}, false
	}

	candidate := behaviorCandidate{
		pkg:     l.pkg,
		digest:  sha256.Sum256([]byte("block|" + exact.text())),
		name:    l.owner,
		pos:     l.stmts[first].node.Pos(),
		end:     l.stmts[last].node.End(),
		kind:    behaviorCandidateBlock,
		weight:  weight,
		effects: effects,
		decl:    l.decl.Pos(),
		loop:    len(members) == 1,
		cost:    cost,
		inputs:  strings.Join(exact.inputs, ","),
	}

	if shrinks && !l.repeats(members, behaviorCoarseKey) {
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
		l.stmts[first].exits && l.dep(first-1, first) {
		return false
	}

	// A merged function returning a slice of a local array moves that array
	// to the heap.
	if l.returnsLocalArray(members) {
		return false
	}

	return !l.jumpedInto(members) && l.movable(first, last, members)
}

func (l *behaviorBlockList) errorCheckedAfter(last int) bool {
	if last+1 >= len(l.stmts) {
		return false
	}

	check, ok := l.stmts[last+1].node.(*ast.IfStmt)
	if !ok || check.Init != nil {
		return false
	}

	checked := nonNilErrorCheck(l.pkg.TypesInfo, check.Cond)
	_, sets := l.stmts[last].access.writes[checked]

	return checked != nil && sets
}

// returnsLocalArray reports whether a variable read after the members is
// assigned a slice of a local array.
func (l *behaviorBlockList) returnsLocalArray(members []int) bool {
	info := l.pkg.TypesInfo
	found := false

	for _, member := range members {
		ast.Inspect(l.stmts[member].node, func(node ast.Node) bool {
			assign, ok := node.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != len(assign.Rhs) {
				return !found
			}

			for idx, rhs := range assign.Rhs {
				slice, isSlice := ast.Unparen(rhs).(*ast.SliceExpr)
				if !isSlice {
					continue
				}

				array, isArrayIdent := ast.Unparen(slice.X).(*ast.Ident)

				target, isTargetIdent := assign.Lhs[idx].(*ast.Ident)
				if !isArrayIdent || !isTargetIdent || info.Uses[array] == nil {
					continue
				}

				_, isArray := info.Uses[array].Type().Underlying().(*types.Array)
				found = found || isArray && info.Uses[array].Parent() != l.pkg.TypesPkg.Scope() &&
					l.usedOutside(info.ObjectOf(target), members)
			}

			return !found
		})
	}

	return found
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
		return !l.inside(pos, members)
	})
}

func (l *behaviorBlockList) inside(pos token.Pos, members []int) bool {
	return slices.ContainsFunc(members, func(member int) bool {
		node := l.stmts[member].node
		return node.Pos() <= pos && pos < node.End()
	})
}

// behaviorBlockCost is what merging copies of a block into one function
// writes, in statements: the function, which returns the results, and at
// each copy a call, with a check for a kept exit.
type behaviorBlockCost struct {
	lines   int
	stmts   int
	result  bool
	exits   bool
	outputs bool
	// folds is set when the statement after the block checks the error that
	// the block's last statement sets, so that check also checks the call.
	folds bool
}

func (l *behaviorBlockList) blockCost(members []int) behaviorBlockCost {
	var cost behaviorBlockCost

	previous := 0

	for _, idx := range members {
		stmt := l.stmts[idx]
		cost.lines += max(0, stmt.lastLine-max(previous+1, stmt.firstLine)+1)
		previous = stmt.lastLine
		cost.stmts += stmt.stmts
		cost.exits = cost.exits || l.stmts[idx].exits
	}
	// A final return becomes return f(...). Other exits require a check
	// at each call, unless an existing error check serves that purpose.
	last := members[len(members)-1]
	if _, ends := l.stmts[last].node.(*ast.ReturnStmt); ends {
		cost.exits = false
	} else {
		cost.outputs = l.outputs(members) > 0
		cost.result = cost.exits || cost.outputs
		cost.folds = l.errorCheckedAfter(last)
	}

	return cost
}

// Use the typed statement stream for lookup as well as exact comparison.
// Type arguments, local names and literal values are resolved when the
// candidate is checked, so they cannot split a template from its callers.
func (l *behaviorBlockList) operations() sharing.Block {
	b := sharing.Block{Decl: l.decl, Pkg: l.pkg.TypesPkg, Uses: l.uses, Escaped: l.escaped,
		Statements: make([]sharing.Statement, len(l.stmts))}
	for i, st := range l.stmts {
		b.Statements[i] = sharing.Statement{
			Node:  st.node,
			Key:   st.shape,
			Nodes: st.nodes,
			Exits: st.exits,
		}
	}

	return b
}

func (c behaviorBlockCost) extraction() int {
	lines := c.keptPerCopy()
	if c.exits && !c.folds {
		lines++ // closing brace of the new exit check
	}

	return lines
}

// keptPerCopy is the call, and for an exit that no later check covers, an
// if and its return. The call sits in that if unless it also keeps outputs.
func (c behaviorBlockCost) keptPerCopy() int {
	if !c.exits || c.folds {
		return 1
	}

	kept := behaviorExitCheckStmts
	if c.outputs {
		kept++
	}

	return kept
}

// saves reports whether merging the copies into one function saves enough
// statements.
func (c behaviorBlockCost) saves(copies int) bool {
	function := c.stmts + 1
	if c.result {
		function++
	}

	return copies*(c.stmts-c.keptPerCopy())-function >= behaviorMinSavedStatements
}

// behaviorStatementCount counts stmt and the statements nested in it. An
// else if counts as its own statement.
func behaviorStatementCount(stmt ast.Stmt) int {
	count := 1

	ast.Inspect(stmt, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.BlockStmt:
			count += len(node.List)
		case *ast.CaseClause:
			count += len(node.Body)
		case *ast.CommClause:
			count += len(node.Body)
		case *ast.IfStmt:
			if _, ok := node.Else.(*ast.IfStmt); ok {
				count++
			}
		}

		return true
	})

	return count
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

// behaviorBranchTargets marks the unlabeled branches that stay inside the
// statement being walked: a break inside its loop, switch or select, and a
// continue inside its loop.
type behaviorBranchTargets struct {
	breaks, continues bool
}

// behaviorExits reports whether a return or branch inside node leaves it.
func behaviorExits(node ast.Node, inside behaviorBranchTargets) bool {
	exits := false

	ast.Inspect(node, func(child ast.Node) bool {
		switch child := child.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			exits = true
		case *ast.BranchStmt:
			exits = exits || inside.leaves(child)
		default:
			if body, targets := inside.enter(child); body != nil {
				exits = exits || behaviorExits(body, targets)
				return false
			}
		}

		return !exits
	})

	return exits
}

func (inside behaviorBranchTargets) leaves(branch *ast.BranchStmt) bool {
	switch {
	case branch.Label != nil:
		return true
	case branch.Tok == token.BREAK:
		return !inside.breaks
	case branch.Tok == token.CONTINUE:
		return !inside.continues
	default:
		return true
	}
}

// enter returns the body of a loop, switch or select, and the branches that
// stay inside it, or nil for any other node.
func (inside behaviorBranchTargets) enter(node ast.Node) (*ast.BlockStmt, behaviorBranchTargets) {
	targets := behaviorBranchTargets{breaks: true, continues: inside.continues}

	switch node := node.(type) {
	case *ast.ForStmt:
		targets.continues = true
		return node.Body, targets
	case *ast.RangeStmt:
		targets.continues = true
		return node.Body, targets
	case *ast.SwitchStmt:
		return node.Body, targets
	case *ast.TypeSwitchStmt:
		return node.Body, targets
	case *ast.SelectStmt:
		return node.Body, targets
	default:
		return nil, inside
	}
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
	called bool,
) (string, bool) {
	switch obj := obj.(type) {
	case *types.Builtin:
		return "builtin:" + obj.Name(), true
	case *types.Const:
		return "const:" + obj.Val().ExactString() + ":" + typeKeys.typeKey(obj.Type()), true
	case *types.PkgName:
		return "package:" + obj.Imported().Path(), true
	case *types.Func:
		if summary, ok := b.calls[FuncObjectKey(obj)]; ok && called {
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
