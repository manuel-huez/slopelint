package lint

import (
	"path/filepath"
	"testing"
)

// Go's crypto/internal/fips140/ecdh declares Curve[P Point[P]]: the
// constraint names its own type parameter. A closure inside such a function
// uses P without declaring it, and encoding its signature once recursed
// until the stack overflowed.
func TestBehaviorCloneEncodesSelfReferencingConstraints(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type Point[P any] interface {
	*P
	Add(p1, p2 P) P
	Bytes() []byte
}

type Curve[P Point[P]] struct {
	newPoint func() P
}

func Double[P Point[P]](c *Curve[P], p P) []byte {
	return c.newPoint().Add(p, p).Bytes()
}

func Twice[P Point[P]](c *Curve[P], p P) []byte {
	add := func(q P) P { return c.newPoint().Add(q, q) }

	return add(p).Bytes()
}
`)

	lintInDir(t, tmp)
}
