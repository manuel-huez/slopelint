package lint

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/design"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const (
	workflowInspect = ".inspect"
	workflowLoad    = ".load"
)

func TestWorkflowGroupsCallbackOutputs(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "stream", "stream.go"), `package stream
func Each(f func()) { run(f) }
func run(f func()){ f() }
func Disabled(f func()){ maybe(false,f) }
func maybe(ready bool,f func()){ if ready{f()} }
type Order struct{ ID int }
type Key struct{ n int }
type Entry struct { Key *Key; Name string; Alias Key; Tag int; At int; Options []Key }
func Keys(o Order)(Key,Key){return Key{o.ID},Key{-o.ID}}
func Options(o Order)Key{return Key{o.ID+1}}
func Publish(e Entry){println(e.Key.n,e.Name,e.Tag,e.At)}
`)
	writeFile(t, filepath.Join(dir, "visitor", "west.go"), `package visitor
import "example.com/sample/stream"
func West(){
 o:=stream.Order{ID:1}
 k,_:=stream.Keys(o)
 v:=stream.Options(o)
 stream.Publish(stream.Entry{Name:"west",Key:&k,Options:[]stream.Key{v}})
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import ("example.com/sample/stream";"example.com/sample/visitor")
type Order=stream.Order
func log(o Order){println(o.ID)}
func audit(o Order){println(o.ID)}
func Serve(o Order){north(o);south(o);stream.Each(visitor.West);swapped(o);reversed(o);aliased(o);disabled(o);changed(o)}
func north(o Order){stream.Each(func(){
 stream.Each(func(){
  log(o)
  audit(o)
  k,_:=stream.Keys(o)
  v:=stream.Options(o)
  stream.Publish(stream.Entry{Key:&k,Name:"north",Options:[]stream.Key{v}})
 })
})}
func south(o Order){stream.Each(func(){
 log(o)
 audit(o)
 k,_:=stream.Keys(o)
 v:=stream.Options(o)
 stream.Publish(stream.Entry{Options:[]stream.Key{v},Name:"south",Key:&k,At:o.ID})
})}
func disabled(o Order){stream.Disabled(func(){stream.Each(func(){
 k,_:=stream.Keys(o)
 v:=stream.Options(o)
 stream.Publish(stream.Entry{Key:&k,Options:[]stream.Key{v}})
})})}
func changed(o Order){
 k,_:=stream.Keys(o)
 v:=stream.Options(o)
 k=v
 stream.Publish(stream.Entry{Key:&k})
}
func swapped(o Order){
 _,k:=stream.Keys(o)
 v:=stream.Options(o)
 stream.Publish(stream.Entry{Key:&k,Alias:v})
}
func reversed(o Order){
 v:=stream.Options(o)
 k,_:=stream.Keys(o)
 stream.Publish(stream.Entry{Key:&k,Options:[]stream.Key{v}})
}
func mutate(e *stream.Entry){e.Key=nil;e.Options=nil}
func aliased(o Order){
 k,_:=stream.Keys(o)
 v:=stream.Options(o)
 e:=stream.Entry{Key:&k,Options:[]stream.Key{v}}
 mutate(&e)
 stream.Publish(e)
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestNorth(t *testing.T){north(Order{})}
`)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(t, p, []string{".Keys", ".Options", ".Publish"}, []string{"audit", "log"})

	if !hasSpan(p.Tests, "TestNorth") {
		t.Fatal("callback lost the test of its enclosing declaration")
	}

	checkWorkflowBindings(t, p)

	for _, name := range []string{"north", "south", "visitor.West"} {
		if !strings.Contains(p.Action, name) {
			t.Fatalf("missing member %s in %s", name, p.Action)
		}
	}
}

func checkWorkflowBindings(t *testing.T, p observe.Refactoring) {
	t.Helper()

	plan := p.Workflow
	if plan == nil || p.AddedLines != len(plan.Additions) || len(plan.Members) != 3 ||
		len(plan.Connections) != 2 ||
		!strings.Contains(plan.Members[0].Name, "stream.Each") {
		t.Fatalf("want two edges on all three registered callbacks: %+v", plan)
	}

	links := strings.Join(plan.Connections, " ")
	if !strings.Contains(links, "argument 1.Key by address") ||
		!strings.Contains(links, "argument 1.Options[0]") {
		t.Fatalf("wrong record paths: %s", links)
	}

	checkWorkflowFields(t, plan)
}

func checkWorkflowFields(t *testing.T, plan *observe.WorkflowPlan) {
	t.Helper()

	kinds := map[string]string{}

	for _, v := range plan.Variations {
		if len(v.Values) != len(plan.Members) {
			t.Fatalf("missing member in %+v", v)
		}

		if _, field, ok := strings.Cut(v.At, "step 3 argument 1."); ok {
			kinds[field] = v.Kind
		}
	}

	if kinds["At"] != "field presence" || kinds["Name"] != "configuration" || len(kinds) != 2 {
		t.Fatalf("wrong field differences: %v", kinds)
	}

	if strings.Count(
		strings.Join(plan.Additions, " "),
		"Accept a base record for argument 1 of step 3",
	) != 1 {
		t.Fatalf(
			"want one argument for both variations of the published record: %+v",
			plan.Additions,
		)
	}
}

func oneWorkflow(t *testing.T, dir string) observe.Refactoring {
	t.Helper()

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var (
		plans []observe.Refactoring
		names []string
	)

	for _, p := range report.Refactorings {
		if p.Kind == design.RepeatedWorkflow {
			plans = append(plans, p)
			names = append(names, p.Action)
		}
	}

	if len(plans) != 1 {
		t.Fatalf("want one workflow, got %d: %s", len(plans), strings.Join(names, " / "))
	}

	return plans[0]
}

func TestWorkflowAcrossOneSidedHelperBoundary(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Send(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct { ID int }
type Draft struct { ID int }
type Config struct{ Retries int; Format string }
func Send(o Order){plain(o);split(o,Config{Format:"short"});wrong(o)}
func inspect(o Order){println(o.ID)}
func load(o Order)(Draft,Draft){return Draft{o.ID},Draft{-o.ID}}
func persist(d Draft,c Config){println(d.ID,c.Retries,c.Format)}
func plain(o Order){
 inspect(o)
 d,_:=load(o)
 persist(d,Config{Retries:o.ID,Format:"short"})
}
func split(o Order,c Config){
 c.Retries=o.ID
 inspect(o)
 d,ok:=prepare(o)
 if ok{persist(d,c)}
}
func prepare(o Order)(Draft,bool){
 d,other:=load(o)
 if o.ID<=0{return other,false}
 return d,true
}
func wrong(o Order){
 inspect(o)
 d,ok:=failed(o)
 if ok{persist(d,Config{})}
}
func failed(o Order)(Draft,bool){
 d,other:=load(o)
 if o.ID<=0{return d,false}
 return other,true
}
`)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(
		t,
		p,
		[]string{workflowInspect, workflowLoad, ".persist"},
		[]string{"prepare"},
	)

	for _, v := range p.Workflow.Variations {
		if v.Kind == "field presence" {
			t.Fatalf("an inherited configuration was reported as missing: %+v", v)
		}
	}

	if strings.Contains(p.Action, "wrong") {
		t.Fatalf("accepted a different result slot: %s", p.Action)
	}
}

func TestWorkflowKeepsDistinctOverlaps(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int }
type Key struct{ n int }
func first(o Order)Key{return Key{o.ID+1}}
func second(o Order)Key{return Key{o.ID-1}}
func save(a,b Key){println(a.n,b.n)}
func Serve(o Order){a(o);shared(o);c(o)}
func a(o Order){
 x:=first(o)
 _=second(o)
 save(x,Key{})
}
func shared(o Order){
 x:=first(o)
 y:=second(o)
 save(x,y)
}
func c(o Order){
 _=first(o)
 y:=second(o)
 save(Key{},y)
}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var got []string

	for _, p := range report.Refactorings {
		if p.Kind != design.RepeatedWorkflow {
			continue
		}

		w := p.Workflow
		if len(w.Members) != 2 || !hasSpan(w.Members, "example.com/sample/lib.shared") ||
			len(w.Connections) != 1 {
			t.Fatalf("joined unrelated links: %+v", w)
		}

		if !strings.Contains(strings.Join(w.Additions, " "), "Accept a callback for argument") {
			t.Fatalf("an intermediate value needs a local builder: %v", w.Additions)
		}

		if w.OverlappingLines == 0 || w.OverlappingLines != p.RemovedLines {
			t.Fatalf("unmarked overlap in shared: %d of %d", w.OverlappingLines, p.RemovedLines)
		}

		got = append(got, w.Connections[0])
	}

	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("want separate handoffs through shared, got %v", got)
	}
}

func TestWorkflowStaggeredHelpersAndLocalTails(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int }
type Draft struct{ ID int }
func inspect(o Order){println(o.ID)}
func load(o Order)Draft{return Draft{o.ID}}
func check(d Draft){println(d.ID>0)}
func persist(d Draft){println(d.ID)}
func audit(d Draft){println("done",d.ID)}
func track(d Draft){println("sent",d.ID)}
func Serve(o Order){a(o);b(o)}
func a(o Order){
 inspect(o)
 d:=load(o)
 finish(d)
 audit(d)
}
func finish(d Draft){
 check(d)
 persist(d)
}
func b(o Order){
 d:=start(o)
 check(d)
 persist(d)
 track(d)
}
func start(o Order)Draft{
 inspect(o)
 return load(o)
}
`)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(
		t,
		p,
		[]string{workflowInspect, workflowLoad, ".check", ".persist"},
		[]string{"audit", "track"},
	)

	if !strings.Contains(strings.Join(p.Workflow.Additions, " "), "Return intermediate") {
		t.Fatalf("no output for the caller's final step: %+v", p.Workflow)
	}
}

func TestWorkflowPrefersConnectedPathAndPreservesScope(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")

	source := `package lib
type Order struct{ ID int }
type Key struct{ n int }
func inspect(o Order){println(o.ID)}
func unrelated(o Order){println(o.ID)}
func load[T any](o Order)Key{return Key{o.ID}}
func save(k Key,kind any){_,ok:=kind.(int);println(k.n,ok)}
func release(o Order){println("release",o.ID)}
func finishA(o Order){println("A",o.ID)}
func finishB(o Order){println("B",o.ID)}
func Serve(o Order){a(o);b(o)}
func a(o Order){
 defer release(o)
 if o.ID>0 {
  inspect(o)
  d:=load[int](o)
  save(d,int(1))
  finishA(o)
  return
 }
 inspect(o);unrelated(o);_=load[int](o);save(Key{},int(1))
}
func b(o Order){
 defer release(o)
 if o.ID>0 {
  inspect(o)
  d:=load[string](o)
  save(d,int64(1))
  finishB(o)
  return
 }
 inspect(o);unrelated(o);_=load[string](o);save(Key{},int64(1))
}
`
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), source)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(
		t,
		p,
		[]string{"defer ", workflowInspect, workflowLoad, ".save"},
		[]string{"(int)", "(int64)", "finishA", "finishB"},
	)

	if !strings.Contains(strings.Join(p.Differences, " "), "type arguments") {
		t.Fatal("missing generic type arguments")
	}

	if p.Workflow.FirstStep != 3 || p.Workflow.Limit == "" ||
		strings.Contains(strings.Join(p.Steps, " "), ".unrelated") {
		t.Fatalf("unsafe extraction or unrelated path: %+v", p.Workflow)
	}
	// Moving a late defer into the extracted helper would run cleanup
	// before the caller's final step. Keep the finding without a cost.
	dir = newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")

	late := strings.NewReplacer(" defer release(o)\n", "", "  finish", "  defer release(o)\n  finish").
		Replace(source)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), late)

	plan := oneWorkflow(t, dir)
	if plan.Workflow.Limit == "" || plan.Workflow.FirstStep != 0 || plan.RemovedLines != 0 ||
		plan.AddedLines != 0 {
		t.Fatalf("unexpected estimate across a deferred effect: %+v", plan.Workflow)
	}
}

func TestWorkflowKeepsOverlappingLargerProtocols(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int }
func inspect(o Order){println(o.ID)}
func load(o Order)Order{return o}
func save(o Order){println(o.ID)}
func x(o Order){println(o.ID)}
func y(o Order){println(o.ID)}
func z(o Order){println(o.ID)}
func u(o Order){println(o.ID)}
func v(o Order){println(o.ID)}
func w(o Order){println(o.ID)}
func Serve(o Order){a(o);b(o);c(o)}
func a(o Order){
 inspect(o)
 save(load(o))
 x(o)
 y(o)
 z(o)
 u(o)
 v(o)
 w(o)
}
func b(o Order){
 inspect(o)
 save(load(o))
 x(o)
 y(o)
 z(o)
 println("b");println(1);println(2)
}
func c(o Order){
 inspect(o)
 save(load(o))
 u(o)
 v(o)
 w(o)
 println("c");println(3);println(4)
}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	count := 0

	for _, p := range report.Refactorings {
		if p.Kind != design.RepeatedWorkflow {
			continue
		}

		count++

		if len(p.Workflow.Members) != 2 || len(p.Steps) != 6 {
			t.Fatalf("joining lost the larger common operations: %v", p)
		}
	}

	if count != 2 {
		t.Fatalf("want two overlapping workflows, got %d", count)
	}
}

func TestWorkflowPopularHandoffDoesNotHideSecondFamily(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")

	var code, calls strings.Builder
	code.WriteString(`package lib
type Order struct{ ID int }
func validate(o Order){println(o.ID)}
func count(o Order){println(o.ID+1)}
func load(o Order) Order{return o}
func save(o Order){println(o.ID+2)}
`)
	// Both families share a popular load → save edge. No other pair of
	// operations identifies the siblings once that edge hits the cap.
	for _, name := range []string{"validate", "count"} {
		for i := range 18 {
			fmt.Fprintf(
				&code,
				"func %s%d(o Order){\n%s(o)\nv:=load(o)\nsave(v)\n}\n",
				name,
				i,
				name,
			)
			fmt.Fprintf(&calls, "%s%d(o)\n", name, i)
		}
	}

	fmt.Fprintf(&code, "func Serve(o Order){\n%s}\n", calls.String())
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), code.String())

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var members []int

	for _, p := range report.Refactorings {
		if p.Kind == design.RepeatedWorkflow {
			members = append(members, len(p.Workflow.Members))
		}
	}

	if !reflect.DeepEqual(members, []int{18, 18}) {
		t.Fatalf("want two independent families of 18, got %v", members)
	}
}

func TestWorkflowRejectsMutatedAggregateInputs(t *testing.T) {
	t.Parallel()

	for name, c := range map[string][2]string{
		"pointee":        {"Pointer:&k", "*e.Pointer=Key{}"},
		"copied pointer": {"Pointer:&k", "change(e)"},
		"slice":          {"Keys:[]Key{k}", "e.Keys[0]=Key{}"},
		"slice view":     {"Keys:[]Key{k}", "view:=e.Keys;view[0]=Key{}"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newTestModule(t)
			writeTestMain(t, dir, "lib.Serve(lib.Order{})")
			writeFile(t, filepath.Join(dir, "lib", "lib.go"), fmt.Sprintf(`package lib
type Order struct{ ID int }
type Key struct{ n int }
type Entry struct{ Pointer *Key; Keys []Key }
func Serve(o Order){a(o);b(o)}
func inspect(o Order){println(o.ID)}
func load(o Order) Key{return Key{o.ID}}
func save(e Entry){println(e.Pointer,len(e.Keys))}
func change(e Entry){*e.Pointer=Key{}}
func a(o Order){
 inspect(o)
 k:=load(o)
 save(Entry{%s})
}
func b(o Order){
 inspect(o)
 k:=load(o)
 e:=Entry{%s}
 %s
 save(e)
}
`, c[0], c[0], c[1]))

			for _, issue := range lintInDir(t, dir) {
				if issue.Kind == design.RepeatedWorkflow {
					t.Fatalf("used a value after it changed: %s", issue.Message)
				}
			}
		})
	}
}

func TestWorkflowKeepsSharedInputAcrossOtherUses(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Key struct{ ID int }
type Order struct{ First,Last Key }
type Red Key
type Blue Key
func Serve(o Order){a(o);b(o);c(o)}
func inspect(k Key){println(k.ID)}
func note(k Key){println(-k.ID)}
func load(k Key) Key{return k}
func save(v any){_,ok:=v.(Red);println(ok)}
func a(o Order){
 inspect(o.First)
 note(o.First)
 k:=load(o.First)
 save(Red(k))
}
func b(o Order){
 inspect(o.First)
 note(o.Last)
 k:=load(o.First)
 save(Blue(k))
}
func c(o Order){
 inspect(o.First)
 note(o.First)
 k:=load(o.Last)
 save(Blue(k))
}
`)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(
		t,
		p,
		[]string{workflowInspect, ".note", workflowLoad, ".save"},
		[]string{".Red", ".Blue"},
	)

	if len(p.Workflow.Members) != 2 || len(p.Workflow.SharedInputs) != 1 ||
		!strings.Contains(p.Workflow.SharedInputs[0], "step 1 argument 1 and step 3") {
		t.Fatalf("want only the same field passed to inspect and load: %+v", p.Workflow)
	}
}

func TestWorkflowAccountsForEarlyErrorsBeforeLocalTails(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")

	source := `package lib
type Order struct{ ID int; Err error }
func Serve(o Order){_ = a(o);_ = b(o)}
func inspect(o Order){println(o.ID)}
func load(o Order)(Order,error){return o,o.Err}
func save(o Order){println(o.ID+1)}
func finishA(o Order)error{println("A",o.ID);return o.Err}
func finishB(o Order)error{println("B",o.ID);return o.Err}
func a(o Order)error{
 inspect(o)
 x,err:=load(o)
 if err!=nil {
  return err
 }
 save(x)
 return finishA(x)
}
func b(o Order)error{
 inspect(o)
 x,err:=load(o)
 if err!=nil {
  return err
 }
 save(x)
 return finishB(x)
}
`
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), source)

	p := oneWorkflow(t, dir)
	if strings.Count(strings.Join(p.Workflow.Additions, " "), "Propagate errors") != 2 {
		t.Fatalf("both local tails still need error guards: %v", p.Workflow.Additions)
	}

	// An error guard in just one member can stop the rest of that
	// implementation. An ordinary optional callback cannot replace it.
	dir = newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")

	source = strings.Replace(
		source,
		"x,err:=load(o)\n if err!=nil {\n  return err\n }",
		"x,_:=load(o)",
		1,
	)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), source)

	p = oneWorkflow(t, dir)
	if p.Workflow.FirstStep != 0 || !strings.Contains(p.Workflow.Limit, "early exit") ||
		p.RemovedLines != 0 {
		t.Fatalf("extracted across an unpaired early exit: %+v", p.Workflow)
	}
}

func TestWorkflowBindsSharedWritesToArguments(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(&lib.State{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Key struct{ ID int }
type State struct{ A,B Key }
func Serve(t *State){a(t);b(t)}
func first(t *State)Key{return t.A}
func second(t *State)Key{return t.B}
func a(t *State){
 x:=first(t)
 y:=second(t)
 finishA(t,x,y)
}
func b(t *State){
 x:=first(t)
 y:=second(t)
 finishB(t,y,x)
}
func finishA(t *State,p,q Key){t.A=p;t.B=q}
func finishB(t *State,p,q Key){t.A=p;t.B=q}
`)
	p := oneWorkflow(t, dir)
	checkWorkflowOrder(
		t,
		p,
		[]string{".first", ".second", "set .A", "set .B"},
		[]string{"step 1 result 1", "step 2 result 1"},
	)

	if !strings.Contains(strings.Join(p.Workflow.Additions, " "), "Accept a callback for value") {
		t.Fatalf("missing adaptation for reordered writes: %v", p.Workflow.Additions)
	}
}

func TestWorkflowComparesTheRecordProducedByCalls(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	// The surrounding work differs. The literal is the complete, typed
	// result of the common calls, even when it is embedded in an index.
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int }
type Key struct{ Owner, Code, Tag int; Class string; Mode any }
type Flags struct { N int }
type Red int
type Blue int
const paid Red=1
const hold Blue=1
func inspect(o Order){println(o.ID)}
type Slot struct{ Current Order }
func account(o Order) Order{return o}
func owner(a Order) int{return a.ID}
func code(a Order) int{return a.ID-1}
func tag(o Order,f Flags) int{return o.ID+f.N}
func Serve(o Order){a(o,1); b(o,2); c(o,3,"hold"); wrong(o,4); d(o,5); e(o,6); fromSlot(&Slot{o},7); twice(o,8)}
func left(o Order){println(o.ID)}
func right(o Order){println(-o.ID)}
func emit(k Key){println(k.Class)}
func d(o Order,n int){
 k:=Key{
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:hold,
  Tag:tag(o,Flags{N:n}),
 }
 left(o)
 emit(k)
}
func e(o Order,n int){
 k:=Key{
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
  Class:"hold",
 }
 right(o)
 emit(k)
}
func a(o Order,n int)Key{
 inspect(o)
 return Key{
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
 }
}
func b(o Order,n int){
 m:=map[Key]bool{}
 m[Key{
  Class:"paid",
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
 }]=true
 println(1);println(2);println(3);println(4);println(5);println(6)
}
func c(o Order,n int,class string) {
 println(6);println(5);println(4);println(3);println(2);println(1)
 k:=Key{
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
  Class:class,
 }
 println(k.Class)
}
func fromSlot(s *Slot,n int)Key{
 return Key{
  Owner:owner(account(s.Current)),
  Code:code(account(s.Current)),
  Mode:paid,
  Tag:tag(s.Current,Flags{N:n}),
 }
}
func twice(o Order,n int)Key{
 println(owner(account(o)),code(account(o)),tag(o,Flags{N:n}))
 return Key{
  Owner:owner(account(o)),
  Code:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
 }
}
func wrong(o Order,n int)Key{
 inspect(o)
 return Key{
  Code:owner(account(o)),
  Owner:code(account(o)),
  Mode:paid,
  Tag:tag(o,Flags{N:n}),
 }
}
`)
	p := oneWorkflow(t, dir)

	w := p.Workflow
	if len(w.Members) != 7 || hasSpan(w.Members, "example.com/sample/lib.wrong") ||
		!strings.Contains(p.Action, "Key.Class") {
		t.Fatalf("did not preserve the output mapping and omitted field: %s", p.Action)
	}

	if !strings.Contains(strings.Join(w.SharedInputs, " "), "separate reads") ||
		!strings.Contains(strings.Join(w.Additions, " "), "by reference") {
		t.Fatalf("assumed loads returned a stable value: %v, %v", w.SharedInputs, w.Additions)
	}

	// Seven old literals occupy 45 lines. The helper is 14 lines,
	// including four inputs, and there is one call at each of seven sites.
	if p.NetLines != 24 {
		t.Fatalf(
			"want 45 - (14 + 7) lines, got %d - %d: %v",
			p.RemovedLines,
			p.AddedLines,
			w.Additions,
		)
	}

	for _, want := range []string{"Red", "Blue", "Accept argument 2", "Accept Key.Mode"} {
		if !strings.Contains(
			strings.Join(p.Differences, " ")+" "+strings.Join(w.Additions, " "),
			want,
		) {
			t.Fatalf("missing %s in %v, %v", want, p.Differences, w.Additions)
		}
	}

	links := strings.Join(w.Connections, " ")
	if !strings.Contains(links, "sets Key.Owner") || !strings.Contains(links, "sets Key.Code") ||
		!strings.Contains(strings.Join(w.Additions, " "), "Accept Key.Class") {
		t.Fatalf("missing output connection or cost: %+v", w)
	}
}

func TestWorkflowTracesHelperResultFields(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int; Lines []int }
type Ticket struct{ ID int }
type Box struct{ Chosen, Other Ticket }
func load(o Order)Ticket{return Ticket{o.ID}}
func selectPair(t Ticket)(Ticket,Ticket){return t,Ticket{-t.ID}}
func record(t Ticket){println(t.ID)}
func Serve(o Order){a(o); b(o); wrong(o)}
func a(o Order){v:=collectA(o); record(v.Chosen)}
func b(o Order){v:=collectB(o); record(v.Chosen)}
func wrong(o Order){v:=collectC(o); record(v.Other)}
func collectA(o Order)Box{
 t:=load(o)
 first,second:=selectPair(t)
 for _,line:=range o.Lines{
  println(1);println(2);println(3);println(4)
  println(5);println(6);println(7);println(line)
 }
 return Box{Chosen:first, Other:second}
}
func collectB(o Order)Box{
 t:=load(o)
 first,second:=selectPair(t)
 return Box{Other:second, Chosen:first}
}
func collectC(o Order)Box{
 t:=load(o)
 first,second:=selectPair(t)
 return Box{Chosen:first, Other:second}
}
`)

	p := oneWorkflow(t, dir)
	if len(p.Workflow.Members) != 2 ||
		hasSpan(p.Workflow.Members, "example.com/sample/lib.wrong") ||
		!strings.Contains(strings.Join(p.Workflow.Connections, " "), "step 2 result 1 feeds") {
		t.Fatalf(
			"did not preserve the selected return field and slot: %s %v",
			p.Action,
			p.Workflow.Connections,
		)
	}
}
