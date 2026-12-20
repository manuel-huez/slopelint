package sibling

import (
	"math/bits"
	"slices"
)

const wordBits = 64

// A set bit marks a column where the longest common subsequence grew
// by one. Updating a row takes one pass over its machine words.
type matcher struct {
	size      int
	positions map[int][]uint64
	row       []uint64
}

func newMatcher(left []int) matcher {
	words := (len(left) + wordBits - 1) / wordBits

	masks := make(map[int][]uint64)
	for i, op := range left {
		if masks[op] == nil {
			masks[op] = make([]uint64, words)
		}

		masks[op][i/wordBits] |= 1 << (i % wordBits)
	}

	return matcher{size: len(left), positions: masks, row: make([]uint64, words)}
}

func (m matcher) similarity(right []int) int {
	clear(m.row)

	for _, op := range right {
		positions := m.positions[op]
		if positions == nil {
			continue
		}

		carry, borrow := uint64(1), uint64(0)

		for i, s := range m.row {
			choices := s | positions[i]
			diff, b := bits.Sub64(choices, s<<1|carry, borrow)
			m.row[i] = choices &^ diff
			carry, borrow = s>>(wordBits-1), b
		}
	}

	common := 0
	for _, mask := range m.row {
		common += bits.OnesCount64(mask)
	}

	return 2 * percent * common / (m.size + len(right))
}

// Charge only for lines with the same ordered operations. Unmatched lines
// remain in each caller. Substitutions remember their concrete values, so
// substituting one field many times still needs only one binding.
type line struct {
	reserved     bool
	steps        []Step
	shape        []int
	begins, ends *Unit
}

func (s *sequence) lines() []line {
	var lines []line

	for i := 0; i < len(s.Steps); {
		end := i + 1
		for end < len(s.Steps) && s.Steps[i].Line == s.Steps[end].Line {
			end++
		}

		blocked := s.Reserved[s.Steps[i].Line]
		s.reserved = s.reserved || blocked
		lines = append(lines, line{steps: s.Steps[i:end], shape: s.shape[i:end], reserved: blocked})
		i = end
	}

	byNumber := make(map[int]int, len(lines))
	for i, row := range lines {
		byNumber[row.steps[0].Line] = i
	}

	for _, u := range s.Units {
		first, ok := byNumber[u.First]

		last, okEnd := byNumber[u.Last]
		if !ok || !okEnd {
			continue
		}

		if lines[first].begins == nil {
			lines[first].begins = &u
		}

		if lines[last].ends == nil {
			lines[last].ends = &u
		}
	}

	return lines
}

type alignment struct {
	bindings          [2]map[int]int
	conflicts         map[[2]int]bool
	operations, equal int
	statements        []int
	rows, peers       []int
	gaps              int
	substitutions     map[[2]string]bool
	common            []string
	differences       []string
}

// Match local names by their declarations. A one-to-many correspondence
// means the copies use a different input, even if the operations align.
func (a *alignment) bind(x, y int) bool {
	if a.bindings[0] == nil {
		a.bindings = [2]map[int]int{make(map[int]int), make(map[int]int)}
	}

	left, right := a.bindings[0][x], a.bindings[1][y]
	if left == 0 && right == 0 {
		a.bindings[0][x], a.bindings[1][y] = y, x
		return true
	}

	if left == y && right == x {
		return true
	}

	if a.conflicts == nil {
		a.conflicts = make(map[[2]int]bool)
	}

	a.conflicts[[2]int{x, y}] = true

	return false
}

type move byte

const (
	skipLeft move = iota
	skipRight
	alignRow
)

func align(left, right sequence) alignment {
	a, b := left.rows, right.rows
	directions := trace(a, b)
	result := alignment{substitutions: make(map[[2]string]bool)}

	for i, j := len(a), len(b); i > 0 && j > 0; {
		switch directions[(i-1)*len(b)+j-1] {
		case alignRow:
			i--
			j--

			result.rows = append(result.rows, i)
			result.peers = append(result.peers, j)
		case skipLeft:
			i--
		case skipRight:
			j--
		}
	}

	slices.Reverse(result.rows)
	slices.Reverse(result.peers)

	kept := 0

	for k, i := range result.rows {
		j := result.peers[k]
		if !paired(a, b, &result, kept, i, j) {
			continue
		}

		if kept > 0 && (result.rows[kept-1]+1 != i || result.peers[kept-1]+1 != j) {
			result.gaps++
		}

		result.rows[kept], result.peers[kept] = i, j
		kept++

		result.match(i, a[i], b[j])
	}

	result.rows, result.peers = result.rows[:kept], result.peers[:kept]

	return result
}

// A closing brace or parenthesis alone earns no credit unless the same
// alignment also contains the two constructs that opened it.
func paired(left, right []line, a *alignment, kept, i, j int) bool {
	for k, op := range left[i].steps {
		if op.Opens == 0 {
			return true
		}

		other := right[j].steps[k]

		n, ok := slices.BinarySearchFunc(
			a.rows[:kept],
			op.Opens,
			func(row, line int) int { return left[row].steps[0].Line - line },
		)
		if ok && right[a.peers[n]].steps[0].Line == other.Opens {
			return true
		}
	}

	return false
}

// Keep one byte per cell for the path and only the current row of
// scores. Equal scores leave the earlier match in place.
func trace(left, right []line) []move {
	path := make([]move, len(left)*len(right))
	scores := make([]int, len(right)+1)

	for i, row := range left {
		before := 0

		for j, other := range right {
			prev := scores[j+1]

			best, dir := prev, skipLeft
			if scores[j] > best {
				best, dir = scores[j], skipRight
			}

			if gain := row.weight(other); gain > 0 && before+gain > best {
				best, dir = before+gain, alignRow
			}

			scores[j+1], before = best, prev
			path[i*len(right)+j] = dir
		}
	}

	return path
}

// Prefer a row with the same field or callee over an unrelated row of
// the same shape. Either copy can insert another similar check.
func (l line) weight(other line) int {
	if !slices.Equal(l.shape, other.shape) {
		return 0
	}

	weight := 1

	for k, op := range l.steps {
		if op.Key != "" && op.Key == other.steps[k].Key {
			weight++
		}
	}

	return weight
}

func (a *alignment) match(index int, left, right line) {
	if left.begins != nil && right.begins != nil {
		a.statements = append(a.statements, index)
	}

	a.operations += len(left.steps)

	for i, op := range left.steps {
		other := right.steps[i]
		if op.Slot != 0 && !a.bind(op.Slot, other.Slot) {
			continue
		}

		if op.Key == other.Key {
			a.equal++
			if op.Label != "" && op.Label == other.Label {
				a.common = append(a.common, op.Label)
			}

			continue
		}

		a.substitute(op, other)
	}
}

func (a *alignment) substitute(op, other Step) {
	key := [2]string{op.Kind + "\x00" + op.Key, other.Key}
	if a.substitutions[key] {
		return
	}

	a.substitutions[key] = true
	if op.Label != "" && other.Label != "" && op.Label != other.Label {
		a.differences = append(a.differences, op.Label+" / "+other.Label)
	}
}
