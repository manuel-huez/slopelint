package sibling

import (
	"go/token"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// A region uses a half-open interval of code-bearing lines in one function.
// The source span in the report also includes intervening blank lines.
type region struct {
	fn         *sequence
	start, end int
}

func (r region) whole() bool {
	return r.start == 0 && r.end == len(r.fn.rows)
}

func (r region) position() token.Position {
	step := r.fn.rows[r.start].steps[0]
	return token.Position{Filename: r.fn.Filename, Line: step.Line, Column: step.Column}
}

func (r region) span() observe.Span {
	if r.whole() {
		return r.fn.Span
	}

	pos := r.position()
	last := r.fn.rows[r.end-1].steps[0]

	return observe.Span{
		Name:     r.fn.Span.Name,
		Position: pos.String(),
		Lines:    last.Line - pos.Line + 1,
	}
}

// Cost counts the lines needed in each caller. A shared implementation
// needs one header, one closing brace and at most one extra return.
type Cost struct {
	Lines  int
	Result bool
}

func (c Cost) Add(other Cost) Cost {
	return Cost{Lines: c.Lines + other.Lines, Result: c.Result || other.Result}
}

func (c Cost) Total() int {
	n := c.Lines + helperLines
	if c.Result {
		n++
	}

	return n
}

type opportunity struct {
	header, caller Cost
	left, right    region
	alignment
	score pair
}

func (o opportunity) cost() int {
	cost := o.caller.Lines + len(o.substitutions) + len(o.conflicts) + o.gaps
	if o.left.fn.Package != o.right.fn.Package {
		cost++
	}

	return cost
}

const seedLines = 4

type seed [seedLines]uint64

// Index adjacent lines independently of the size and signature of their
// callers. Ignore common seeds and verify each proposed run against the
// original operations before considering it, including runs in one function.
func repeatedSections(
	methods []sequence,
	stats *observe.Comparisons,
	freq map[string]int,
) []opportunity {
	buckets := sectionIndex(methods)
	costs := make(map[region]Cost)

	var found []opportunity

	for _, positions := range buckets {
		if len(positions) > maxBucket {
			continue
		}

		for i, right := range positions {
			for _, left := range positions[:i] {
				if left.fn == right.fn && left.end > right.start {
					continue
				}

				stats.Sections++

				if p, ok := sharedRun(left, right, costs); ok && p.distinctive(freq) {
					found = append(found, p)
				}
			}
		}
	}

	return found
}

func sectionIndex(methods []sequence) map[seed][]region {
	buckets := make(map[seed][]region)

	for i := range methods {
		fn := &methods[i]

		var key seed
		for end, row := range fn.rows {
			copy(key[:], key[1:])

			key[seedLines-1] = operationHash(row.shape)
			if end+1 >= seedLines && fn.rows[end+1-seedLines].begins != nil &&
				len(buckets[key]) <= maxBucket {
				buckets[key] = append(buckets[key], region{fn, end + 1 - seedLines, end + 1})
			}
		}
	}

	return buckets
}

func sharedRun(left, right region, costs map[region]Cost) (opportunity, bool) {
	lengths := sharedEnds(left, right)
	for _, count := range slices.Backward(lengths) {
		left.end, right.end = left.start+count, right.start+count
		if left.whole() && right.whole() {
			continue
		}

		header, caller := left.cost(costs), right.cost(costs)
		if header.Lines != 0 && caller.Lines != 0 {
			return describeSection(left, right, header, caller), true
		}
	}

	return opportunity{}, false
}

func describeSection(left, right region, header, caller Cost) opportunity {
	result := alignment{substitutions: make(map[[2]string]bool)}
	for i := range left.end - left.start {
		result.match(left.start+i, left.fn.rows[left.start+i], right.fn.rows[right.start+i])
		result.rows = append(result.rows, left.start+i)
		result.peers = append(result.peers, right.start+i)
	}

	return opportunity{
		header: header, caller: caller,
		left: left, right: right,
		alignment: result,
		score:     pair{shape: percent, detail: percent * result.equal / result.operations},
	}
}

func (r region) cost(cache map[region]Cost) Cost {
	if existing, ok := cache[r]; ok {
		return existing
	}

	first := r.fn.rows[r.start].begins
	last := r.fn.rows[r.end-1].ends
	cost := first.Cost(first.Index, last.Index)
	cache[r] = cost

	return cost
}

// Stop at the source block's span limit. A trailing defer or jump can
// prevent extracting a longer run while leaving its prefix useful.
func sharedEnds(left, right region) []int {
	a, b := left.fn.rows[left.start:], right.fn.rows[right.start:]

	length := min(len(a), len(b))
	if left.fn == right.fn {
		length = min(length, right.start-left.start)
	}

	var ends []int

	for i := range length {
		x, y := a[i], b[i]
		if !x.within(a[0].begins) || !y.within(b[0].begins) || !slices.Equal(x.shape, y.shape) {
			break
		}

		if i+1 >= seedLines && x.ends != nil && y.ends != nil && x.ends.List == a[0].begins.List &&
			y.ends.List == b[0].begins.List {
			ends = append(ends, i+1)
		}
	}

	return ends
}

func (l line) within(first *Unit) bool {
	return !l.reserved && l.steps[0].Line <= first.Limit
}
