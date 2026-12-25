package outline

import (
	"fmt"
	"regexp"
	"strconv"
)

// Function is one Rust, TypeScript or Python function as its callers see it.
type Function struct {
	Name string
	Pos  Pos
	// Public marks a function that code outside the package can use.
	Public bool
	// Method marks a function of a type, Self one that a value of it calls.
	Method bool
	Self   bool
	// Fixed marks a function that its uses alone cannot judge: test code, a
	// trait's method, or one that an attribute or framework can call.
	Fixed  bool
	Params []Param
	// Slots is the number of parameters that take a position, and Rest marks
	// one that takes all further arguments.
	Slots int
	Rest  bool
	// Result is the type a caller gets after it handles None and Err. It is
	// empty when there is none or a type alias can hide it.
	Result string
	// Constant is the only value the function returns after other work.
	Constant   string
	Conditions []Condition
}

// Param is one parameter after the receiver, or one field of a parameter
// that the function takes apart.
type Param struct {
	Name string
	Bool bool
	Pos  Pos
	// Slot is the position of the argument, and Key the name that a keyword
	// argument or the field of an object argument has.
	Slot  int
	Key   string
	Field bool
	// Optional parameters get Default when a call leaves them out.
	Optional bool
	Default  string
	// Type names the type of the parameter if that is one name.
	Type string
	// Stored marks a parameter that only fills a field, as in a dataclass.
	Stored bool
}

// Argument is what one call shows about one of its arguments.
type Argument struct {
	// Constant is empty when the argument is not one.
	Constant string
	// Known holds what the caller proves, with $ in place of the argument.
	Known map[string]bool
}

// Form is how a call names what it calls.
type Form uint8

const (
	// Qualified calls go through a module or type, as in module.f(), or do
	// not show what they go through.
	Qualified Form = iota
	Bare
	// OnValue calls go through a value, as in value.f() and self.f().
	OnValue
)

// Call is one call by name.
type Call struct {
	Name string
	Form Form
	Pos  Pos
	// Args are the arguments by slot: a position, a keyword, or a position
	// and a field as in 0.name for an object argument whose fields all show.
	Args map[string]Argument
	// Count is the number of positional arguments.
	Count int
	// Open marks a call that spreads a value over its arguments.
	Open bool
	// Dropped marks a call whose caller ignores the result.
	Dropped bool
	Test    bool
}

// CanMean reports whether the form of call fits function. Another function of
// that name, as in a library, can answer a call that does not fit.
func (call Call) CanMean(function Function) bool {
	if function.Method {
		return call.Form != Bare
	}

	return call.Form != OnValue
}

// Argument returns what call passes for param. It reports false when the
// call does not fit the function.
func (call Call) Argument(param Param, shift int) (Argument, bool) {
	if call.Open {
		return Argument{}, false
	}

	slot := strconv.Itoa(param.Slot + shift)

	if param.Field {
		object, given := call.Args[slot]
		if _, shown := call.Args[slot+"."]; given && !shown {
			return Argument{}, object.Constant == ""
		}

		slot += "." + param.Key
	}

	if arg, given := call.Args[slot]; given {
		return arg, true
	}

	if arg, given := call.Args[param.Key]; given && !param.Field {
		return arg, true
	}

	return Argument{Constant: param.Default}, param.Optional
}

// Uses holds the names a file uses. Calls are the names a method call or a
// path can mean, Names those that a plain name or a path can mean, and
// Values those that can pass a function on instead of calling it.
type Uses struct {
	Calls  map[string]bool
	Names  map[string]bool
	Values map[string]bool
}

func newUses() Uses {
	return Uses{
		Calls:  make(map[string]bool),
		Names:  make(map[string]bool),
		Values: make(map[string]bool),
	}
}

func (uses Uses) anyUse(name string) {
	uses.Calls[name], uses.Names[name], uses.Values[name] = true, true, true
}

var rsWord = regexp.MustCompile(`\w+`)

// useEveryWord counts every word of a file that Parse does not walk as each
// kind of use, so what only that file uses is not reported.
func (file *File) useEveryWord(src []byte) {
	file.begin()

	for _, match := range rsWord.FindAll(src, -1) {
		word := string(match)
		file.Uses.anyUse(word)
		file.Shapes.Set[word] = true
		// Nothing shows what runs this code or what it loads.
		file.Reach.body("")[word], file.Reach.Loads[word] = true, true
	}
}

func (file *File) begin() {
	file.Uses, file.Shapes, file.Reach = newUses(), newShapes(), newReach()
}

func (file *File) smell(pos Pos, kind, format string, args ...any) {
	file.Smells = append(file.Smells, Smell{
		Pos: pos, Kind: kind, Message: fmt.Sprintf(format, args...),
	})
}
