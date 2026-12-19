package observe

import (
	"cmp"
	"go/token"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// Report describes the decisions in production functions reached from
// test inputs. A known result applies only if execution reaches the check.
type Report struct {
	Unavailable string     `json:"unavailable,omitempty"`
	Functions   int        `json:"functions"`
	Decisions   int        `json:"decisions"`
	Fixed       int        `json:"fixed"`
	Both        int        `json:"both"`
	Unknown     int        `json:"unknown"`
	Obstacles   []Obstacle `json:"obstacles,omitempty"`
}

// Obstacle counts a decision once per cause, even across many test inputs.
// Alone is the number for which no other cause was observed.
type Obstacle struct {
	Reason    string `json:"reason"`
	Decisions int    `json:"decisions"`
	Alone     int    `json:"alone"`
	Example   string `json:"example"`
}

type causes uint16

const (
	unknownInput causes = 1 << iota
	memoryRead
	fieldRead
	elementRead
	joined
	unavailableCall
	dynamicCall
	varyingReturn
	limited
	operation
)

var reasons = map[causes]string{
	unknownInput:    "unknown argument",
	memoryRead:      "memory read",
	fieldRead:       "unknown field",
	elementRead:     "collection access",
	joined:          "merged values",
	unavailableCall: "call without a usable body",
	dynamicCall:     "indirect call",
	varyingReturn:   "unresolved return value",
	limited:         "input limit",
	operation:       "unsupported operation or value",
}

type observation struct {
	certain outcome
	missing causes
}

// Diagnostics must never add facts to the proof or spend its analysis
// budget. Read only the values already evaluated for this input.
func (p *paths) observe(b *ssa.If, value, known bool, values bindings) {
	evidence := p.observations[b]

	switch {
	case known && value:
		evidence.certain |= takesTrue
	case known:
		evidence.certain |= takesFalse
	default:
		const maxOperands = 128

		remaining := maxOperands

		missing := values.obstacles(b.Cond, &remaining)
		if p.open && missing&unknownInput != 0 {
			missing = missing&^unknownInput | limited
		}

		evidence.missing |= missing
	}

	p.observations[b] = evidence
}

func (p bindings) obstacles(v ssa.Value, remaining *int) causes {
	if *remaining <= 0 {
		return operation
	}

	*remaining--

	switch x := v.(type) {
	case *ssa.Parameter:
		return unknownInput
	case *ssa.Phi:
		return joined
	case *ssa.Extract:
		return p.obstacles(x.Tuple, remaining)
	case *ssa.Call:
		if arg := lengthOperand(x); arg != nil {
			return p.obstacles(arg, remaining)
		}

		return p.callObstacle(x)
	case *ssa.Field, *ssa.FieldAddr:
		return fieldRead
	case *ssa.Lookup, *ssa.Index, *ssa.IndexAddr, *ssa.Range, *ssa.Next:
		return elementRead
	case *ssa.ChangeType:
		return p.obstacles(x.X, remaining)
	case *ssa.UnOp:
		return p.readObstacle(x, remaining)
	case *ssa.BinOp:
		return p.binaryObstacles(x, remaining)
	}

	return operation
}

func (p bindings) binaryObstacles(x *ssa.BinOp, remaining *int) causes {
	var missing causes

	for _, arg := range []ssa.Value{x.X, x.Y} {
		if !p.values[arg].known() {
			missing |= p.obstacles(arg, remaining)
		}
	}

	if missing == 0 {
		return operation
	}

	return missing
}

func (p bindings) readObstacle(x *ssa.UnOp, remaining *int) causes {
	if x.Op == token.NOT {
		return p.obstacles(x.X, remaining)
	}

	if x.Op != token.MUL {
		return operation
	}

	switch x.X.(type) {
	case *ssa.FieldAddr:
		return fieldRead
	case *ssa.IndexAddr:
		return elementRead
	}

	return memoryRead
}

func (p bindings) callObstacle(call *ssa.Call) causes {
	switch {
	case call.Call.StaticCallee() == nil:
		if _, ok := call.Call.Value.(*ssa.Builtin); ok {
			return operation
		}

		return dynamicCall
	case p.returns.resolve(call) == nil:
		return unavailableCall
	default:
		return varyingReturn
	}
}

func (p *paths) summarize(r *Report, counts map[causes]*Obstacle) {
	r.Functions++
	for branch, observation := range p.observations {
		r.Decisions++

		switch {
		case observation.certain == either:
			r.Both++
		case observation.missing == 0:
			r.Fixed++
		default:
			r.Unknown++

			pos := branch.Cond.Pos()
			if !pos.IsValid() {
				pos = p.Function.Pos()
			}

			observation.count(counts, p.Function.String()+" at "+sourcePoint(p.Files, pos))
		}
	}
}

func (r *Report) rankObstacles(counts map[causes]*Obstacle) {
	for _, item := range counts {
		r.Obstacles = append(r.Obstacles, *item)
	}

	slices.SortFunc(r.Obstacles, func(a, b Obstacle) int {
		return cmp.Or(
			cmp.Compare(b.Alone, a.Alone),
			cmp.Compare(b.Decisions, a.Decisions),
			strings.Compare(a.Reason, b.Reason),
		)
	})
}

func (o observation) count(counts map[causes]*Obstacle, example string) {
	for bit, reason := range reasons {
		if o.missing&bit == 0 {
			continue
		}

		if counts[bit] == nil {
			counts[bit] = &Obstacle{Reason: reason, Example: example}
		}

		item := counts[bit]

		item.Decisions++
		if o.missing == bit {
			item.Alone++
		}

		if example < item.Example {
			item.Example = example
		}
	}
}
