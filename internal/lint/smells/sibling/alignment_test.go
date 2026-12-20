package sibling

import (
	"math/rand/v2"
	"testing"
)

// Compare the bit-parallel recurrence against ordinary dynamic programming,
// including borrow across word boundaries and reuse for several candidates.
func TestOrderedSimilarity(t *testing.T) {
	t.Parallel()

	random := rand.New(rand.NewPCG(45, 93))
	steps := func(length int) []int {
		seq := make([]int, length)
		for i := range seq {
			seq[i] = random.IntN(7)
		}

		return seq
	}

	for _, size := range []int{1, 63, 64, 65, 129, 257} {
		left := steps(size)

		matcher := newMatcher(left)
		for _, right := range [][]int{nil, steps(1), steps(97), steps(321), left} {
			row := make([]int, len(right)+1)

			for _, op := range left {
				before := 0

				for j, value := range right {
					previous := row[j+1]
					if op == value {
						row[j+1] = before + 1
					} else {
						row[j+1] = max(row[j], previous)
					}

					before = previous
				}
			}

			want := 200 * row[len(right)] / (size + len(right))
			if got := matcher.similarity(right); got != want {
				t.Fatalf("lengths %d and %d scored %d, want %d", size, len(right), got, want)
			}
		}
	}
}
