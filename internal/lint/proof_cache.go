package lint

import (
	"go/types"
	"path/filepath"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
	"golang.org/x/tools/go/ssa"
)

// The whole-repository cache supplies final diagnostics. A successful
// check also remains useful when the report is requested again or an
// unrelated package changes. Reuse the ordinary analysis cache's clean
// result for a single proof obligation. Never cache a partial proof.
type proofCache struct {
	opts Options
	keys map[*types.Package]string
}

const proofNamespace = "proofs"

func consolidationOptions(
	opts Options,
	inputs []repoPackageInput,
	results map[string]repoPackageLintResult,
	pkgs []*smells.Package,
) smells.Consolidations {
	var plans smells.Consolidations

	if opts.CacheEnabled {
		proofs := proofCache{opts: opts, keys: make(map[*types.Package]string, len(pkgs))}
		for i, pkg := range pkgs {
			key := results[inputs[i].importPath].cacheKey
			if key == "" {
				continue
			}

			type source struct{ Name, Hash string }

			files := make([]source, len(inputs[i].files))
			for j, f := range inputs[i].files {
				files[j] = source{f.RelativePath, f.SHA256}
			}

			digest, err := analysisCacheFingerprintKey(struct {
				Package, Version string
				Files            []source
			}{key, pkg.TypesPkg.GoVersion(), files})
			if err == nil {
				proofs.keys[pkg.TypesPkg] = digest
			}
		}

		plans.Reuse, plans.ReuseOutputs = proofs.rewrite, proofs.outputs
	}

	return plans
}

func (c proofCache) lookup(key any) (bool, func()) {
	cache, err := analysisCacheForSourceRoot("", c.opts, proofNamespace, func() (string, error) {
		return analysisCacheFingerprintKey(key)
	})
	if err != nil {
		return false, nil
	}

	if entry, ok := cache.load(); ok && entry.Issues != nil && len(entry.Issues) == 0 &&
		entry.Exports == nil &&
		entry.Dependencies == nil {
		if c.opts.CacheHitHook != nil {
			c.opts.CacheHitHook(proofNamespace)
		}

		return true, nil
	}

	return false, func() {
		_ = writeAnalysisCacheEntry(
			cache.shared,
			cache.path,
			analysisCacheEntry{Issues: []analysisCacheIssue{}},
		)
	}
}

// Package fingerprints include the analyzer build, source, compile
// configuration and imported type APIs. Edits use file-relative offsets.
func (c proofCache) rewrite(proposal rewrite.Proposal) (bool, func()) {
	type change struct {
		Package, File string
		Start, End    int
		Text          string
	}

	var (
		edits []change
		keys  []string
	)
	for _, p := range proposal.Packages {
		key := c.keys[p.TypesPkg]
		if key == "" {
			return false, nil
		}

		keys = append(keys, key)

		for _, e := range proposal.Edits[p.TypesPkg] {
			f := p.FSet.File(e.Start)
			if f == nil || f != p.FSet.File(e.End) {
				return false, nil
			}

			edits = append(
				edits,
				change{key, filepath.Base(f.Name()), f.Offset(e.Start), f.Offset(e.End), e.Text},
			)
		}
	}

	return c.lookup(struct {
		Packages []string
		Proof    string
		Edits    []change
	}{keys, proposal.Proof, edits})
}

// Include the bodies behind direct calls, even if a callee's signature
// stayed the same. A call outside the loaded graph prevents reuse.
func (c proofCache) outputs(a, b *ssa.Function) (bool, func()) {
	const maxFunctions = 64

	type dependency struct{ Function, Package string }

	var keys []dependency

	queue := []*ssa.Function{a, b}
	seen := make(map[*ssa.Function]bool)

	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]

		if seen[f] {
			continue
		}

		seen[f] = true
		if len(seen) > maxFunctions || f.Pkg == nil || c.keys[f.Pkg.Pkg] == "" {
			return false, nil
		}

		keys = append(keys, dependency{f.String(), c.keys[f.Pkg.Pkg]})
		for _, block := range f.Blocks {
			for _, instr := range block.Instrs {
				if call, ok := instr.(*ssa.Call); ok {
					if callee, ok := call.Call.Value.(*ssa.Function); ok {
						queue = append(queue, callee)
					}
				}
			}
		}
	}

	return c.lookup(keys)
}
