package sibling

import (
	"go/ast"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// Each alignment lists row numbers in source order. Every member has a
// mapping for each shared row, even when it inserted other statements.
type correspondence struct {
	rows, peers []int
}

func (c correspondence) peer(row int) int {
	i, _ := slices.BinarySearch(c.rows, row)
	return c.peers[i]
}

func intersection(a, b []int) []int {
	if len(a) == 0 {
		return b
	}

	common := make([]int, 0, min(len(a), len(b)))
	for len(a) > 0 && len(b) > 0 {
		switch {
		case a[0] < b[0]:
			a = a[1:]
		case a[0] > b[0]:
			b = b[1:]
		default:
			common = append(common, a[0])
			a, b = a[1:], b[1:]
		}
	}

	return common
}

// A pair of aligned calls can link helpers only where the corresponding
// line contributed to the saving for the entire family.
func (g *family) calls(yield func(*ast.FuncDecl, *ast.FuncDecl) bool) {
	for _, row := range g.shared {
		for j, op := range g.reference.fn.rows[row].steps {
			if op.Call == nil {
				continue
			}

			for i, member := range g.members {
				peer := g.matching[i].peer(row)

				callee := member.fn.rows[peer].steps[j].Call
				if callee != nil && callee != op.Call && !yield(op.Call, callee) {
					return
				}
			}
		}
	}
}

func (g *family) runs() []observe.SharedLines {
	var runs []observe.SharedLines

	for _, row := range g.shared {
		number := g.reference.fn.rows[row].steps[0].Line

		siblings := make([]int, len(g.members))
		for i, member := range g.members {
			peer := g.matching[i].peer(row)
			siblings[i] = member.fn.rows[peer].steps[0].Line
		}

		if n := len(runs); n > 0 && adjacent(runs[n-1], number, siblings) {
			runs[n-1].Lines++
			continue
		}

		runs = append(runs, observe.SharedLines{Reference: number, Siblings: siblings, Lines: 1})
	}

	return runs
}

func adjacent(run observe.SharedLines, number int, siblings []int) bool {
	if run.Reference+run.Lines != number {
		return false
	}

	for i, line := range siblings {
		if run.Siblings[i]+run.Lines != line {
			return false
		}
	}

	return true
}
