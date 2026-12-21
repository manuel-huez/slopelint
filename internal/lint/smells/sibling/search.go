// Package sibling finds similar implementations for human review. A match
// never authorizes redirecting a call or dropping a branch.
package sibling

import (
	"cmp"
	"go/ast"
	"go/token"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// Step separates the kind of operation from the concrete value it uses.
// Only resolved direct calls link a function to a helper.
type Step struct {
	Slot             int
	Kind, Key, Label string
	Line, Column     int
	Opens            int // opening source line, for a closing delimiter
	Call             *ast.FuncDecl
}

type Function struct {
	Reserved                     map[int]bool
	Units                        []Unit
	Decl                         *ast.FuncDecl
	Package, Signature, Filename string
	Span                         observe.Span
	Steps                        []Step
}

// Unit is one complete statement. List identifies its
// enclosing block so a section cannot cross a scope boundary.
type Unit struct {
	Index              int
	Cost               func(first, last int) Cost
	List               token.Pos
	First, Last, Limit int
}

type Match struct {
	ReferencePackage string
	Target           *ast.FuncDecl
	Start            token.Position
	Groups           []observe.FunctionGroup
	Evidence         string
	Matched, Added   int
}

const (
	minSteps  = 2 * shingle
	MaxSteps  = 1536
	MinLines  = seedLines + 2
	shingle   = 10
	maxBucket = 64
	maxPeers  = 48
	percent   = 100
	minShape  = 40
	minDetail = percent / 3
	minVotes  = shingle / 2
	// Two uncommon pairs of resolved names can nominate a comparison
	// even when there are no long identical sequences of syntax.
	namedVotes = minVotes/2 + 1
)

type sequence struct {
	reserved bool
	*Function
	index         int
	shape, detail []int
	keys          []feature
	rows          []line
}

type pair struct {
	left, right   int
	shape, detail int
}

type dictionary map[string]int

func (d dictionary) id(s string) int {
	if id := d[s]; id != 0 {
		return id
	}

	id := len(d) + 1
	d[s] = id

	return id
}

// Index uses the same operation sequence for the typed helper check and
// the similarity search. Hashes only nominate candidates for verification.
type Index struct {
	symbols dictionary
	methods []sequence
}

// Add returns the key for grouping implementations within a package.
func (ix *Index) Add(fn *Function) uint64 {
	if ix.symbols == nil {
		ix.symbols = make(dictionary)
	}

	s := encode(fn, ix.symbols)
	if len(fn.Steps) >= minSteps {
		ix.methods = append(ix.methods, s)
	}

	return operationHash(s.shape)
}

// Compare skips declarations already claimed by stronger checks.
func (ix *Index) Compare(skip map[*ast.FuncDecl]bool, stats *observe.Comparisons) []Match {
	ix.methods = slices.DeleteFunc(ix.methods, func(s sequence) bool { return skip[s.Decl] })

	methods := ix.methods
	for i := range methods {
		methods[i].index = i
		methods[i].keys = methods[i].fingerprints()
		methods[i].rows = methods[i].lines()
	}

	stats.Indexed = len(methods)

	postings := make(map[feature][]int)

	for index, fn := range methods {
		for _, key := range fn.keys {
			if len(postings[key]) <= maxBucket {
				postings[key] = append(postings[key], index)
			}
		}
	}

	return families(methods, comparePairs(methods, postings, stats), stats)
}

func comparePairs(
	methods []sequence,
	postings map[feature][]int,
	stats *observe.Comparisons,
) []pair {
	var pairs []pair

	for i, fn := range methods {
		peers := shortlist(methods, postings, i)
		if len(peers) > maxPeers {
			peers = peers[:maxPeers]
			stats.Limited++
		}

		stats.Pairs += len(peers)
		if len(peers) == 0 {
			continue
		}

		shapes := newMatcher(fn.shape)
		details := newMatcher(fn.detail)

		for _, j := range peers {
			shape := shapes.similarity(methods[j].shape)
			if shape < minShape {
				continue
			}

			detail := details.similarity(methods[j].detail)
			if detail >= minDetail {
				pairs = append(pairs, pair{left: j, right: i, shape: shape, detail: detail})
			}
		}
	}

	return pairs
}

func encode(fn *Function, symbols dictionary) sequence {
	seq := sequence{
		Function: fn,
		shape:    make([]int, len(fn.Steps)),
		detail:   make([]int, len(fn.Steps)),
	}
	for i, step := range fn.Steps {
		seq.shape[i] = symbols.id(step.Kind)

		seq.detail[i] = seq.shape[i]
		if step.Key != "" {
			seq.detail[i] = symbols.id(step.Kind + "\x00" + step.Key)
		}
	}

	return seq
}

type feature struct {
	hash uint64
	kind uint8
}

const (
	window uint8 = iota
	namedPair
	whole
)

func operationHash(ops []int) uint64 {
	const prime = 16777619

	var key uint64
	for _, op := range ops {
		key = key*prime + uint64(op)
	}

	return key
}

// Nominate pairs using either adjacent operations or a sequence of
// resolved fields and calls. The latter can survive different loop
// syntax or an extra check. Hashes never decide a finding.
func (s sequence) fingerprints() []feature {
	const nearby = 3

	keys := make([]feature, 0, len(s.shape))

	var recent [nearby]int

	for i, op := range s.Steps {
		if i+shingle <= len(s.shape) {
			keys = append(keys, feature{operationHash(s.shape[i : i+shingle]), window})
		}

		if op.Label == "" {
			continue
		}

		for _, prev := range recent {
			if prev != 0 && prev != s.detail[i] {
				keys = append(keys, feature{operationHash([]int{prev, s.detail[i]}), namedPair})
			}
		}

		copy(recent[1:], recent[:])
		recent[0] = s.detail[i]
	}

	slices.SortFunc(keys, func(a, b feature) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.kind, b.kind))
	})

	return append(slices.Compact(keys), feature{operationHash(s.shape), whole})
}

func shortlist(methods []sequence, postings map[feature][]int, index int) []int {
	votes := make(map[int]int)
	keys := methods[index].keys
	length := len(methods[index].shape)

	for _, key := range keys {
		matches := postings[key]
		if key.kind == whole {
			if matches[0] != index {
				votes[matches[0]] += max(minVotes, len(keys))
			}

			continue
		}

		if len(matches) > maxBucket {
			continue
		}

		for _, peer := range matches {
			if peer >= index {
				break
			}

			other := len(methods[peer].shape)
			if (length+other)*minShape <= 2*percent*min(length, other) {
				if key.kind == namedPair {
					votes[peer] += namedVotes
				} else {
					votes[peer]++
				}
			}
		}
	}

	var peers []int

	for peer, weight := range votes {
		if weight >= minVotes {
			peers = append(peers, peer)
		}
	}

	slices.SortFunc(
		peers,
		func(a, b int) int { return cmp.Or(cmp.Compare(votes[b], votes[a]), cmp.Compare(a, b)) },
	)

	return peers
}
