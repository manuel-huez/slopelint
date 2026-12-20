package design

import "slices"

// Compare an operation in a private helper with the same operation
// written directly by a sibling. Use the same owner restriction for
// indexing and for following a call. A common helper is already shared.
func includingCallers(clients []*workflowBody) []*workflowBody {
	out := slices.Clone(clients)
	for _, b := range clients {
		for range workflowDepth {
			b = b.onlyCaller()
			if b == nil {
				break
			}

			if !slices.Contains(out, b) {
				out = append(out, b)
			}

			if len(out) > workflowFanout {
				return nil
			}
		}
	}

	return out
}

func (b *workflowBody) onlyCaller() *workflowBody {
	if len(b.parents) == 1 &&
		!slices.ContainsFunc(b.uses, func(u callbackUse) bool { return u.arg >= 0 }) {
		for parent := range b.parents {
			return parent
		}
	}

	return nil
}

func (s *workflowSearch) outlined(b, other *workflowBody, allow pathSet, depth int) []workflowPath {
	var paths []workflowPath

	original := b.trace()
	if depth == 0 {
		return original
	}

	for i, path := range original {
		if allow&(1<<i) == 0 {
			continue
		}

		steps := s.expand(path, b, other, depth)
		if steps != nil {
			if paths == nil {
				paths = slices.Clone(original)
			}

			paths[i].steps = steps
		}
	}

	if paths == nil {
		return original
	}

	return paths
}

// Expand a call only if it supplies an operation present directly
// on the other side. Calls unique to both sides are compared by gap.
func (s *workflowSearch) expand(
	path workflowPath,
	b, other *workflowBody,
	depth int,
) []*workflowStep {
	var out []*workflowStep

	start := 0

	for i, step := range path.steps {
		target := b.called(step)
		if target == nil || target.onlyCaller() != b || target == other ||
			other.matches(step) || !target.contributes(other, depth-1) {
			continue
		}

		inner := s.inlineExit(path, step, target, other, depth)
		if inner.exit == nil {
			continue
		}

		out = append(out, path.steps[start:i]...)
		out = append(out, step.enter(inner.exit))
		out = append(out, inner.steps...)

		start = i + 1
		if len(out)+len(path.steps)-start > workflowSteps {
			return nil
		}
	}

	if out == nil {
		return nil
	}

	return append(out, path.steps[start:]...)
}

// Stay on one compatible exit. Do not mix the operations of different
// arms even if both arms could be reached by this caller.
func (s *workflowSearch) inlineExit(
	parent workflowPath,
	at *workflowStep,
	target, other *workflowBody,
	depth int,
) workflowPath {
	allowed := s.allowed(parent, at, target)

	var best workflowPath

	score := 0

	for i, path := range target.trace() {
		if allowed&(1<<i) == 0 {
			continue
		}

		if depth > 1 {
			if steps := s.expand(path, target, other, depth-1); steps != nil {
				path.steps = steps
			}
		}

		count := 0

		for _, step := range path.steps {
			if other.matches(step) {
				count++
			}
		}

		if count > score {
			best, score = path, count
		}
	}

	return best
}
