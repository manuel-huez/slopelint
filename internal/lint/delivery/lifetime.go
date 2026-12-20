package delivery

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"golang.org/x/tools/go/ssa"
)

// Deleting a slice element clears storage. An earlier copy of the slice
// header can still observe that zero. Keep the write unless we can show
// both exclusive access and the lifetime of every borrowed element.
type queueLife struct {
	index    *Index
	key      string
	contents *projection
	clears   []demand
	shrinks  []ssa.Instruction
	reads    []borrow
}

type borrow struct {
	start, read ssa.Instruction
}

func (l *queueLife) observe(f *frame, start, read ssa.Instruction) {
	if start == nil {
		return
	}

	for f != nil && read != nil && start.Parent() != read.Parent() {
		l.reads = append(l.reads, borrow{nil, read})
		read = f.call
		f = f.caller
	}

	if read != nil {
		l.reads = append(l.reads, borrow{start, read})
	}
}

func (l *queueLife) write(f *frame, path *projection, w *ssa.Store) bool {
	if path.rest != l.contents.rest {
		return false
	}

	if _, ok := w.Addr.(*ssa.IndexAddr); !ok {
		return false
	}

	v, ok := w.Val.(*ssa.Const)
	if !ok || v.Value != nil {
		return false
	}

	l.clears = append(l.clears, demand{in: f, at: w, value: v, path: path.rest})
	l.shrinks = append(l.shrinks, w)

	return true
}

func (l *queueLife) visibleClears() ([]demand, bool) {
	if l == nil || len(l.shrinks) == 0 {
		return nil, true
	}

	active, exclusive := l.accessors()
	if !exclusive || !l.borrowedCopiesEnd(active) {
		return nil, false
	}

	return slices.DeleteFunc(
		l.clears,
		func(clear demand) bool { return l.retired(clear, active) },
	), true
}

// Only calls that can retain the object matter. A goroutine receiving
// just a copied element need not end before the queue is shortened.
func (l *queueLife) accessors() (map[*ssa.Function]bool, bool) {
	active := make(map[*ssa.Function]bool)
	refs := l.index.fields[l.key]

	var todo []*ssa.Function
	for _, ref := range refs {
		todo = append(todo, ref.Parent())
	}

	t := l.index.Canonical(refs[0].X.Type())

	for len(todo) > 0 {
		fn := todo[0]
		todo = todo[1:]

		if active[fn] {
			continue
		}

		active[fn] = true
		if l.index.capturesOwner(fn, t) {
			return nil, false
		}

		if !l.index.hasOwner(fn, t) {
			continue
		}

		callers := l.index.calls.callers(fn)
		if callers.reason != "" {
			return nil, false
		}

		for _, site := range callers.sites {
			if _, sync := site.(*ssa.Call); !sync {
				return nil, false
			}

			todo = append(todo, site.Parent())
		}
	}

	return active, true
}

func (g *Index) hasOwner(fn *ssa.Function, t types.Type) bool {
	for _, v := range fn.Params {
		if types.Identical(g.Canonical(v.Type()), t) {
			return true
		}
	}

	return false
}

func (g *Index) capturesOwner(fn *ssa.Function, t types.Type) bool {
	for _, v := range fn.FreeVars {
		u := g.Canonical(v.Type())
		if types.Identical(u, t) || types.Identical(u, types.NewPointer(t)) {
			return true
		}
	}

	return false
}

// A dispatch can use a copy before removing it. Reject any path that
// invalidates the borrowed view and then reaches the copy without reloading.
func (l *queueLife) borrowedCopiesEnd(active map[*ssa.Function]bool) bool {
	for _, b := range l.reads {
		if !l.liveAtRead(b, active) {
			return false
		}
	}

	return true
}

func (l *queueLife) liveAtRead(b borrow, active map[*ssa.Function]bool) bool {
	return walkInstructions(b.read, backward,
		func(op ssa.Instruction) boundary {
			if op == b.start {
				return stopPath
			}

			if slices.Contains(l.shrinks, op) || l.accesses(active, op) {
				return conflictPath
			}

			return nextInstruction
		},
	)
}

func (l *queueLife) accesses(active map[*ssa.Function]bool, op ssa.Instruction) bool {
	c, ok := op.(ssa.CallInstruction)
	return ok && active[l.index.calls.definition(c.Common().StaticCallee())]
}

func (l *queueLife) retired(w demand, active map[*ssa.Function]bool) bool {
	return walkInstructions(w.at, forward,
		func(op ssa.Instruction) boundary {
			if l.resets(op, w.in.choice.root) {
				return stopPath
			}

			for _, borrow := range l.reads {
				if op == borrow.read {
					return conflictPath
				}
			}

			switch op.(type) {
			case *ssa.Return, *ssa.Panic, *ssa.Go, *ssa.Defer:
				return conflictPath
			}

			if l.accesses(active, op) {
				return conflictPath
			}

			return nextInstruction
		},
	)
}

func (l *queueLife) resets(ins ssa.Instruction, owner ssa.Value) bool {
	store, ok := ins.(*ssa.Store)
	if !ok {
		return false
	}

	field, ok := store.Addr.(*ssa.FieldAddr)
	if !ok || unbox(field.X) != owner ||
		deadcode.FieldKey(owner.Type(), []int{field.Field}) != l.key {
		return false
	}

	if c, ok := store.Val.(*ssa.Const); ok {
		return c.IsNil()
	}

	view, ok := store.Val.(*ssa.Slice)
	if !ok || constantIndex(view.High) != 0 {
		return false
	}

	load, ok := view.X.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return false
	}

	addr, ok := load.X.(*ssa.FieldAddr)

	return ok && unbox(addr.X) == owner && addr.Field == field.Field
}

type boundary int

const (
	nextInstruction boundary = iota
	stopPath
	conflictPath
)

type direction uint8

const (
	backward direction = iota
	forward
)

// Walk each block once, plus the starting portion. Revisiting the initial
// block through a loop must inspect the other side of the starting point.
func walkInstructions(
	anchor ssa.Instruction,
	dir direction,
	visit func(ssa.Instruction) boundary,
) bool {
	start := anchor.Block()

	pos := slices.Index(start.Instrs, anchor)
	if dir == forward {
		pos++
	}

	todo := []*ssa.BasicBlock{start}
	seen := make(map[*ssa.BasicBlock]bool)

	for len(todo) > 0 {
		b := todo[0]
		todo = todo[1:]

		if pos < 0 {
			if seen[b] {
				continue
			}

			seen[b] = true

			pos = 0
			if dir == backward {
				pos = len(b.Instrs)
			}
		}

		result := walkBlock(b.Instrs, pos, dir, visit)
		pos = -1

		if result == conflictPath {
			return false
		}

		if result == stopPath {
			continue
		}

		todo = dir.extend(todo, b)
	}

	return true
}

func (dir direction) extend(todo []*ssa.BasicBlock, b *ssa.BasicBlock) []*ssa.BasicBlock {
	if dir == forward {
		return append(todo, b.Succs...)
	}

	for _, pred := range b.Preds {
		if possibleEdge(pred, b) {
			todo = append(todo, pred)
		}
	}

	return todo
}

// SSA keeps the initial 0 < n branch of an integer range even for a
// constant n. Its false edge can incorrectly add an uninitialized value
// to the result after a nonempty loop.
func possibleEdge(from, to *ssa.BasicBlock) bool {
	branch, ok := from.Instrs[len(from.Instrs)-1].(*ssa.If)
	if !ok {
		return true
	}

	test, ok := branch.Cond.(*ssa.BinOp)
	if !ok {
		return true
	}

	left, right := integerLiteral(test.X), integerLiteral(test.Y)
	if left == nil || right == nil {
		return true
	}

	if constant.Compare(left, test.Op, right) {
		return from.Succs[0] == to
	}

	return from.Succs[1] == to
}

func walkBlock(
	ins []ssa.Instruction,
	pos int,
	dir direction,
	visit func(ssa.Instruction) boundary,
) boundary {
	ops := slices.All(ins[pos:])
	if dir == backward {
		ops = slices.Backward(ins[:pos])
	}

	for _, op := range ops {
		if result := visit(op); result != nextInstruction {
			return result
		}
	}

	return nextInstruction
}
