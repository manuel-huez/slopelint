package sharing

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

const (
	construction = iota + 1
	extraction
)

// Search uses the same loaded build, rules for verification and proof
// cache for whole functions, statements and values.
type Search struct {
	Packages   []rewrite.Package
	Importer   types.Importer
	Reuse      rewrite.Reuse
	Dependency func(string) *rewrite.Package
	Forward    func(*types.Info, *ast.FuncDecl) *types.Func
	ParamLimit int
	FitsHelper func(rewrite.Package, *ast.FuncDecl) bool
}

// Block holds the statement boundaries and object uses already computed
// by the exact clone analysis. Keys only select candidates.
type Block struct {
	Pkg        *types.Package
	Decl       *ast.FuncDecl
	Statements []Statement
	Uses       map[types.Object][]token.Pos
	Escaped    map[types.Object]struct{}
}

type Statement struct {
	Node  ast.Stmt
	Key   uint64
	Nodes int
	Exits bool
}

// Site is a whole declaration unless Start and End delimit a section.
type Site struct {
	Decl       *ast.FuncDecl
	Start, End token.Pos
}

type index struct {
	Search
	stats *observe.Comparisons
	pkgs  map[string]*rewrite.Package
	// Dependencies may supply evidence. They are never edit targets.
	dependencies map[string]*rewrite.Package
	blocks       map[*types.Package][]*Block

	functions []*Block
	checks    map[*types.Package]int
	delegates map[string]string
}

// Find tries to call an existing implementation before introducing one.
// Resolve conflicting edits against the original build, never against a
// previous suggestion.
func (s Search) Find(blocks []Block, stats *observe.Comparisons) []Match {
	x := index{
		delegates:    make(map[string]string),
		Search:       s,
		stats:        stats,
		checks:       make(map[*types.Package]int),
		pkgs:         make(map[string]*rewrite.Package),
		dependencies: make(map[string]*rewrite.Package),
		blocks:       make(map[*types.Package][]*Block),
	}
	for i := range s.Packages {
		p := &s.Packages[i]
		x.pkgs[p.TypesPkg.Path()] = p
	}

	x.collect(blocks)
	owners, ordered := x.templates()

	groups := make([][]cluster, len(s.Packages))
	for i, p := range s.Packages {
		groups[i] = x.windows(p, owners)
	}

	matches := distinct(append(x.reuseBodies(ordered), x.constructors()...))

	taken := occupied{}
	for _, m := range matches {
		taken.mark(m.Members)
	}

	for i, p := range s.Packages {
		matches = append(matches, x.extract(p, groups[i], taken)...)
	}

	return matches
}

// Charge each verification to the package that owns the proposed
// implementation, including reuse of an existing function.
func (x *index) reserve(pkg *types.Package) bool {
	if x.checks[pkg] >= maxChecks {
		x.stats.Limited++
		return false
	}

	x.checks[pkg]++

	return true
}

func (x *index) collect(blocks []Block) {
	for i := range blocks {
		b := &blocks[i]

		x.blocks[b.Pkg] = append(x.blocks[b.Pkg], b)
		if b.top() {
			x.functions = append(x.functions, b)
			x.stats.Indexed++
		}
	}
}

func distinct(matches []Match) []Match {
	// Earlier phases have priority. Within a phase keep the cheaper edit.
	slices.SortStableFunc(matches, func(a, b Match) int {
		return cmp.Or(cmp.Compare(a.priority, b.priority), a.Change.Delta.Compare(b.Change.Delta))
	})

	used := occupied{}

	return slices.DeleteFunc(matches, func(m Match) bool {
		if slices.ContainsFunc(m.Members, used.overlaps) {
			return true
		}

		used.mark(m.Members)

		return false
	})
}
