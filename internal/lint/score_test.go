package lint

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestClosedWorldMatchesScorePredicates(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `println(lib.Live())`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type plan struct {reads []int}
func Live()int{return cost(plan{})}
func cost(p plan)int{
    if len(p.reads)==0{return 0}
    return p.reads[0]
}`)

	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	for _, test := range []struct {
		input, failure string
		zero, cap      bool
	}{
		{"p", "got!=2", true, true},
		{"p", "2>got", true, true},
		{"p", "got==0", true, false},
		{"p", "got>=3", false, false},
		{"p", "got<=1", true, true},
		{"plan{reads:[]int{-2}}", "got!=-2", true, false},
		// The original already returns zero for an empty plan.
		{"plan{}", "got!=2", false, false},
	} {
		writeFile(t, filepath.Join(dir, "lib", "cost_test.go"), `package lib
import "testing"
func TestCost(t *testing.T){
    p:=plan{reads:[]int{2}}
    if got:=cost(`+test.input+`); `+test.failure+`{t.Fatal(got,p)}
}`)

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		message := joinMessages(issues)
		if !hasIssueKind(issues, "test_only_input") ||
			strings.Contains(message, "Forcing cost to return 0") != test.zero ||
			strings.Contains(message, "Capping cost at 1") != test.cap {
			t.Fatalf("wrong evidence for %+v:\n%s", test, message)
		}
	}
}

const choiceProgram = `package lib
import "example.com/sample/filter"
type Plan struct{ Reads,Rows []int }
type Output struct{ Rows []int }
func Resolve(options []Plan) Output {
    which:=choose(options)
    return Output{Rows:filter.Keep(which.Rows)}
}
func choose(options []Plan) Plan {
    selected:=options[0]
    best:=weight(selected)
    for _,opt:=range options[1:] {
        if best==0{break}
        if n:=weight(opt);n<best{selected=opt;best=n}
    }
    return selected
}
func weight(opt Plan) int{return cost(opt)}
func cost(opt Plan)int {
    if len(opt.Reads)==0{return 0}
    misses:=0
    for _,id:=range opt.Reads {
        if missing(id){misses++}
    }
    return misses
}
func missing(id int)bool{return id<0}
`

const choiceScenario = `package lib_test
import("testing"; "example.com/sample/lib")
func TestResolve(t *testing.T){
    options:=[]lib.Plan{
        {Reads:[]int{-1},Rows:[]int{1}},
        {Reads:[]int{1,2},Rows:[]int{2,3}},
    }
    got:=lib.Resolve(options)
    if len(got.Rows)!=2{t.Fatal(got)}
}`

type choiceModule struct {
	root, production string
	opts             Options
}

func newChoiceModule(t *testing.T) choiceModule {
	t.Helper()
	dir := newTestModule(t)
	writeTestMain(t, dir, `println(len(lib.Resolve([]lib.Plan{{Rows:[]int{1}}}).Rows))`)
	writeFile(t, filepath.Join(dir, "filter", "rows.go"), `package filter
func Keep(rows []int) []int{
    var kept []int
    for _,v:=range rows {
        if v>0 {kept=append(kept,v)}
    }
    return kept
}`)
	production := filepath.Join(dir, "lib", "lib.go")
	writeFile(t, production, choiceProgram)

	return choiceModule{
		root: dir, production: production,
		opts: Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()},
	}
}

func (m choiceModule) check(
	t *testing.T,
	source string,
	bound, capSame bool,
	evidence ...string,
) string {
	t.Helper()
	writeFile(t, filepath.Join(m.root, "lib", "resolve_test.go"), source)

	issues, err := LintRepository(t.Context(), nil, m.root, m.opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	messages := joinMessages(issues)
	if !hasIssueKind(issues, "test_only_input") ||
		strings.Contains(messages, "Forcing cost to return 0 after its work") != bound ||
		strings.Contains(messages, "Capping the result at 1 keeps the same option") != capSame {
		t.Fatalf("want bound=%v same choice=%v, got:\n%s", bound, capSame, messages)
	}

	for _, want := range evidence {
		if !strings.Contains(messages, want) {
			t.Fatalf("missing evidence %q in:\n%s", want, messages)
		}
	}

	return messages
}

func TestClosedWorldComparesChoicesWithLengthChecks(t *testing.T) {
	t.Parallel()

	m := newChoiceModule(t)

	m.check(
		t,
		choiceScenario,
		true,
		true,
		"code at lib.go:21-25 cannot run if the field is always zero in production",
		"requires len(Resolve.Rows) = 2. Forcing cost to return 0 after its work limits that length to 1",
	)
	// Two misses versus one. Capping the score makes this a tie and
	// selects the first option, which has too few rows.
	different := strings.Replace(choiceScenario, "{-1}", "{-1,-2}", 1)
	different = strings.Replace(different, "{1,2}", "{-1,2}", 1)

	_, later, _ := strings.Cut(different, "func TestResolve")

	const tieProof = "Capping cost at 1 limits that length to 1"
	m.check(t, choiceScenario+"\nfunc TestTies"+later, true, false, tieProof)

	// Test cases often start after setup checks or inside a subtest.
	// Only the callback passed to testing.T.Run supplies evidence.
	nested := choiceScenario + `
func TestSubtests(t *testing.T) {
    for _,name:=range []string{"scores"}{
        t.Run(name,func(t *testing.T){
            t.Log(name)
            t.Run("ties",func` + later + `)
        })
    }
}`
	m.check(t, strings.Replace(nested, `t.Run("ties",func`, `_=(func`, 1), true, true)
	benchmark := strings.NewReplacer("TestSubtests", "BenchmarkScores", "*testing.T", "*testing.B").
		Replace(nested[len(choiceScenario):])
	m.check(t, choiceScenario+benchmark, true, true)

	m.check(t, nested, true, false, tieProof)
	m.check(
		t,
		strings.Replace(choiceScenario, "options:=", "if testing.Short(){return};options:=", 1),
		true,
		true,
	)
	m.check(
		t,
		strings.Replace(
			choiceScenario,
			"got:=",
			"if testing.Short(){options[0]=options[1]};got:=",
			1,
		),
		false,
		false,
	)

	m.check(t, strings.Replace(choiceScenario, "Rows:[]int{1}", "Rows:[]int{1,2}", 1), false, false)
	// The unedited program would already fail this assertion.
	m.check(
		t,
		strings.Replace(choiceScenario, "Rows:[]int{2,3}", "Rows:[]int{2,3,4}", 1),
		false,
		false,
	)

	// The chosen rows may stay the same even when the score itself is part
	// of the contract. An explicit score check takes priority on replay.
	scoreFile := filepath.Join(m.root, "lib", "cost_test.go")
	// Unchecked callers must not exhaust the budget for either test.
	var helpers strings.Builder
	helpers.WriteString("package lib\nimport \"testing\"\n")

	for i := range defaultMaxStates {
		fmt.Fprintf(&helpers, "func log%d(t *testing.T){ t.Log(cost(Plan{})) }\n", i)
	}

	writeFile(t, scoreFile, helpers.String())
	m.check(t, choiceScenario, true, true)
	writeFile(t, scoreFile, helpers.String()+`
func pair() Plan {return Plan{Reads: []int{-1,-2}}}
func TestScore(t *testing.T) {
    if got:=cost(pair());got<2 {t.Fatal(got)}
}`)
	m.check(t, choiceScenario, true, false, "requires cost >= 2. Capping cost at 1")
}

func TestClosedWorldBoundsScoreReplaysAndRejectsSharedEffects(t *testing.T) {
	t.Parallel()
	m := newChoiceModule(t)

	for _, change := range []string{
		"alias:=options; alias[0]=options[1]",
		"mutate:=func(){options[0]=options[1]};mutate()",
		"mutate:=func(p *lib.Plan){p.Rows=[]int{2,3}};mutate(&options[0])",
	} {
		m.check(t, strings.Replace(choiceScenario, "got:=", change+";got:=", 1), false, false)
	}

	array := strings.Replace(choiceScenario, "options:=[]", "raw:=[2]", 1)
	m.check(
		t,
		strings.Replace(array, "got:=", "options:=raw[:];raw[0]=raw[1];got:=", 1),
		false,
		false,
	)

	alias := strings.Replace(
		choiceProgram,
		"which:=choose",
		"view(options)[0]=options[1];which:=choose",
		1,
	)
	writeFile(t, m.production, alias+`
var flag bool
func view(opts []Plan) []Plan{if flag{return opts}; return opts[:]}
`)
	m.check(t, choiceScenario, false, false)

	// Unknown item outcomes permit a 2 then 1 witness in the opposite
	// order. Only the return used here is bounded for a single item.
	opaque := strings.Replace(
		choiceProgram,
		"return id<0",
		"return cache[id]",
		1,
	) + "\nvar cache map[int]bool\n"
	penalty := strings.Replace(opaque, "misses:=0", "if len(opt.Rows)>10{return 9}; misses:=0", 1)
	writeFile(t, m.production, penalty)

	_, later, _ := strings.Cut(choiceScenario, "func TestResolve")
	first := strings.Replace(choiceScenario, "Reads:[]int{1,2}", "Reads:[]int{1}", 1)

	m.check(
		t,
		first+"\nfunc TestLarger"+later,
		true,
		true,
		"modeled scores 2 then 1",
		"at most 1 for one item",
	)

	penalty = strings.Replace(
		opaque,
		"return misses",
		"if len(opt.Rows)>10{misses=9};return misses",
		1,
	)
	writeFile(t, m.production, penalty)

	if msg := m.check(
		t,
		choiceScenario,
		true,
		true,
	); strings.Contains(
		msg,
		"at most 1 for one item",
	) {
		t.Fatalf("one item can still incur a penalty at the same return:\n%s", msg)
	}

	resolver, _, _ := strings.Cut(choiceProgram, "func choose")
	// The cap would make the slice panic before returning the same item.
	writeFile(t, m.production, resolver+`
func choose(opts []Plan) Plan {
    b:=opts[1]
    n:=cost(opts[0])
    if n==0 {return opts[0]}
    _=opts[n-2:]
    return b
}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    return 2
}
`)
	m.check(t, choiceScenario, true, false)

	// The first score affects the second through global state. Replaying
	// both with fixed scores could hide a different winner.
	writeFile(t, m.production, resolver+`
var bias int
func choose(opts []Plan) Plan {
    n:=cost(opts[0])
    bias=n
    if n>0 && cost(opts[1])==1{return opts[1]}
    return opts[0]
}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    if len(o.Reads)==1{return 2}
    if bias==2{return 1}
    return 0
}
`)
	m.check(t, choiceScenario, true, false)
	// The effect of a recursive call can escape through a resultless
	// helper, even when both outer scores are at most one.
	recursive, _, _ := strings.Cut(choiceProgram, "func cost")
	cycle := recursive + `
var bias int
var nested bool
func record(o Plan){nested=true;bias=cost(o);nested=false}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    if nested{return 2}
    if len(o.Reads)==1{record(o);return 1}
    if bias==2{return 0}
    return 1
}
`
	writeFile(t, m.production, cycle)
	m.check(t, choiceScenario, false, false)

	cycle = strings.Replace(cycle, "which:=choose", "reenter=cost;which:=choose", 1)
	cycle = strings.Replace(cycle, "bias=cost", "bias=reenter", 1)
	writeFile(t, m.production, cycle+"\nvar reenter func(Plan) int\n")
	m.check(t, choiceScenario, false, false)
	writeFile(t, m.production, strings.Replace(choiceProgram, "return misses", "return 0", 1))
	m.check(t, choiceScenario, false, false)
	writeFile(t, m.production, choiceProgram)

	m.opts.MaxStates = 1

	m.check(t, choiceScenario, false, false)
}
