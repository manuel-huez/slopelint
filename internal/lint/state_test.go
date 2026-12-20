package lint

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/design"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestClosedWorldAssertionRequiresAllCallerTypes(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		"lib.Start(nil); lib.Other(2); lib.Other(3.0); lib.Generic[int](); lib.Generic[string]()",
	)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type ID struct{ Number int }
type Envelope struct{ Value any }
func Start(v *ID) {
 e:=Envelope{Value:v}
 relay(e)
 mixed(v)
 checked(v)
 unknown(v)
}
func relay(e Envelope){ decode(e.Value) }
func decode(value any) {
 id, ok:=value.(*ID)
 if !ok { impossible() }
 if id==nil { println("typed nil") }
}
func impossible(){ println("different representation") }
func mixed(input any) {
 _, ok:=input.(*ID)
 if !ok { println("called by a test") }
}
func checked(input any) {
 _,ok:=input.(*ID)
 ok = flip()
 if !ok { println("overwritten") }
}
var flip = func() bool { return false }
func unknown(input any) {
 _,ok:=input.(*ID)
 if !ok { println("open") }
}
func Other(v any) {
 fn:=unknown
 fn(v)
 _,ok:=v.(int)
 if !ok { println("float") }
}
func Generic[T any](){
 _,ok:=any((*int)(nil)).(*T)
 concrete(ok)
}
func concrete(ok bool){
 if ok {println("int")}
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestUntypedNil(t *testing.T){ mixed(nil) }
`)

	report := new(observe.Report)
	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var guards []int

	for _, issue := range issues {
		if issue.Kind == apiOverkillKind && strings.Contains(issue.Message, "concrete") {
			t.Fatalf("generic caller fixed a downstream parameter: %s", issue.Message)
		}

		if issue.Kind == redundantConditionKind {
			guards = append(guards, issuePosition(issue).Line)
		}
	}

	if len(guards) != 1 || guards[0] != 14 ||
		!strings.Contains(joinMessages(issues), "impossible") {
		t.Fatalf(
			"want only the forwarded type guard and its cascade, got %v, %s",
			guards,
			joinMessages(issues),
		)
	}
}

func TestStateTypesSeparateProducerAndConsumerEvidence(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Send(); lib.Receive()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type packet struct { Data any }
type other struct { Data any }
type start struct{ number int }
type stop struct{ message string }
type alias = *start
func Send() {
 a:=packet{Data:(*start)(nil)}
 inspect(a)
 a=makePacket(stop{"done"})
 relay(a.Data)
 replaced(42)
}
func makePacket(v any) packet { return wrap(v) }
func wrap(v any) packet { return packet{Data:v} }
func replaced(v any){ v=nil;println(packet{Data:v}.Data) }
func Receive(){
 b:=other{Data:stop{"unrelated"}}
 _, ok:=b.Data.(stop)
 println(ok)
}
func inspect(a packet) {
 switch x:=a.Data.(type) {
 case alias: println(x)
 default: panic("bad packet")
 }
}
func relay(x any){ consume(x) }
func consume(x any) {
 if v,ok:=x.(stop); ok { println(v.message) }
}
func inactive() { relay(packet{Data:42}.Data) }
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestOther(t *testing.T){ p:=makePacket(false);relay(p.Data);inspect(packet{Data:false}) }
`)

	report := new(observe.Report)
	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var plans []observe.Refactoring

	for _, p := range report.Refactorings {
		if p.Kind == design.NarrowState {
			plans = append(plans, p)
		}
	}

	if len(plans) != 1 || plans[0].Target.Name != "packet.Data" {
		t.Fatalf("state plans = %+v, diagnostics = %s", plans, joinMessages(issues))
	}

	checkStateTypes(t, plans[0])
}

func checkStateTypes(t *testing.T, p observe.Refactoring) {
	t.Helper()

	if len(p.Variants) != 2 || len(p.Tests) == 0 || len(p.Limits) == 0 || p.NetLines != 0 {
		t.Fatalf("missing typed assignments, test or open path: %+v", p)
	}

	for i, variant := range p.Variants {
		if len(variant.Writes) != 1 || len(variant.Accepts) != 1 ||
			variant.Writes[0].Name != []string{"Send", "wrap"}[i] ||
			variant.Accepts[0].Name != []string{"inspect", "consume"}[i] ||
			!strings.HasSuffix(variant.Type, []string{".start", ".stop"}[i]) {
			t.Fatalf("unrelated field, test input or lost typed nil: %+v", variant)
		}
	}

	if !hasSpan(p.Variants[1].Inputs, "Send") {
		t.Fatal("missing production argument to the forwarding constructor")
	}
}

func TestStateTypesThroughCallbacksAndGenericWrites(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{entry: `
 lib.Run()
 v,ok:=lib.FromMain()
 if ok{lib.Observe(lib.Job{State:v})}`, core: `package core
type Job struct { State any }
func Put[U,T any](unused U, value T) Job {
 return Job{State:value}
}
func PrivateWrite[T any](v T)Job{
 type local struct{V T}
 return Job{State:local{V:v}}
}
func Channel[T any](c chan T)Job{return Job{State:c}}
type Fixed struct{}
func Constant[T any](T)Job{return Job{State:&Fixed{}}}
func assign(v any)Job{return Job{State:v}}
func Publish(makeValue func() (any,bool))Job{
 return session(func()Job{
  v,ok:=makeValue()
  if !ok{return Job{}}
  return session(func()Job{return assign(v)})
 })
}
func session(f func()Job)Job{return f()}
func After(create func()(any,bool))Job{
 v,ok:=create()
 send:=func()Job{return assign(v)}
 if !ok{return Job{}}
 return send()
}
func Conditional(makeValue func(bool)(any,bool), enabled bool)Job{
 v,ok:=makeValue(enabled)
 if !ok{return Job{}}
 return Job{State:v}
}
func Gated(makeValue func()(any,bool), enabled bool)Job{
 v,ok:=makeValue()
 if !enabled || !ok{return Job{}}
 return Job{State:v}
}
func Never(create func()(any,bool), enabled bool)Job{
 send:=func()Job{
  v,ok:=create()
  if !ok{return Job{}}
  return assign(v)
 }
 if !enabled{return Job{}}
 return send()
}
func Replaced(create func()any)Job{
 v:=create()
 run:=func()Job{return assign(v)}
 v=nil
 return run()
}
`, lib: `package lib
import "example.com/sample/core"
type tag int
type payload struct{ valid bool }
type raw struct{}
type Job=core.Job
type captured int
type echoed int
type initial int
type A0 = int
type A1 = map[*A0]*A0
type A2 = map[*A1]*A1
type A3 = map[*A2]*A2
type A4 = map[*A3]*A3
type A5 = map[*A4]*A4
type A6 = map[*A5]*A5
type A7 = map[*A6]*A6
type A8 = map[*A7]*A7
func FromMain()(any,bool){return initial(0),true}
func Observe(j core.Job){_,ok:=j.State.(struct{V int});println(ok)}
func id(v any)(any,bool){return v,true}
func Run(){
 first(core.Put("unused",tag(1)))
 Observe(core.PrivateWrite(42))
 Observe(core.Channel(make(chan int)))
 Observe(core.Constant(1))
 Observe(core.Put[int,A8](0,nil))
 if v,ok:=id(echoed(2));ok{first(core.Job{State:v})}
 v:=any(captured(3))
 second(core.Publish(func()(any,bool){return v,true}))
 first(core.After(func()(any,bool){return 1.0,false}))
 first(core.Conditional(func(b bool)(any,bool){return uint(3),b},false))
 first(core.Gated(func()(any,bool){return int64(4),true},false))
 first(core.Never(func()(any,bool){return uint64(0),true},false))
 absent:=false
 first(core.After(func()(any,bool){return int32(0),absent}))
 send(true)
 direct(true)
 neverWritten(false)
 second(core.Publish(func()(any,bool){ return 2.0,false }))
 first(core.Replaced(func()any{return 'x'}))
}
func neverWritten(enabled bool){
 v,ok:=ifEnabled(enabled)
 if ok{first(core.Job{State:v})}
}
func ifEnabled(enabled bool)(any,bool){
 if enabled{return complex(2,1),true}
 return nil,false
}
func direct(valid bool){
 v,ok:=open(valid)
 if ok{second(core.Job{State:v})}
}
func open(valid bool)(any,bool){ return decode(valid) }
func decode(valid bool)(any,bool){
 if valid{return &raw{},true}
 return "not emitted",false
}
func send(ok bool){
 second(core.Publish(func()(any,bool){
  if !ok{return false,false}
  return payload{valid:ok},true
 }))
}
func first(j core.Job){_,ok:=j.State.(tag);println(ok)}
func second(j core.Job){_,ok:=j.State.(payload);println(ok)}
func unused(){first(core.Put(false,42))}
`, tests: `package lib
import ("testing";"example.com/sample/core")
func TestOther(t *testing.T){first(core.Put(1,"test"));second(core.Publish(func()(any,bool){return 1,true}))}
`}).analyze(t)
	for _, plan := range report.Refactorings {
		if plan.Kind != design.NarrowState {
			continue
		}

		const run = "Run"

		want := []struct{ suffix, write, input string }{
			{".Fixed", "Constant", run},
			{".raw", "direct", ""},
			{"chan int", "Channel", run},
			{".captured", "assign", run},
			{".echoed", run, ""},
			{".initial", "main", ""},
			{".payload", "assign", "send"},
			{".tag", "Put", run},
		}
		if len(plan.Variants) != len(want) {
			t.Fatalf("unrelated inputs or missing variants: %+v", plan.Variants)
		}

		for i, v := range plan.Variants {
			w := want[i]
			if !strings.HasSuffix(v.Type, w.suffix) || !hasSpan(v.Writes, w.write) ||
				w.input != "" && !hasSpan(v.Inputs, w.input) {
				t.Fatalf("want %v, got %+v", w, v)
			}
		}

		return
	}

	t.Fatal("no state observations for generic and callback writers")
}

func TestTypeDispatchUsesCurrentCallers(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type task struct { Body any; Data []byte }
type start struct{}
type end struct{}
func Serve() {
 run(task{Body:start{},Data:[]byte{1}})
 run(task{Body:end{}})
 checked(task{Body:start{}})
 permissive(task{Body:start{}})
 permissive(task{Body:end{}})
 overwritten(task{Body:start{}})
 reused(task{Body:start{}})
 filtered(task{Body:start{}})
}
func run(t task) (batch,error) {
 switch t.Body.(type){
 case start: return relay(t,false),nil
 case end: return batch{},nil
 default: impossible(); return batch{},nil
 }
}
type batch struct { Next []task }
func relay(t task,b bool)batch{return pick(t,b)}
func pick(t task,b bool)batch{
 if b{return batch{Next:[]task{{Body:"unreachable"}}}}
 if _,ok:=t.Body.(end);ok{return batch{Next:[]task{{Body:"wrong case"}}}}
 return follow(t)
}
func reused(t task) []task {
 switch t.Body.(type){
 case start:
  base:=make([]task,1)
  out:=append(base[:0],task{Body:"overwritten"})
  base[0].Body=true
  return out
 }
 return nil
}
func overwritten(t task) []task {
 switch t.Body.(type){
 case start:
  xs:=[]task{{Body:"stale"}}
  xs[0].Body=true
  return xs
 }
 return nil
}
func follow(t task) batch {
 unrelated:=task{Body:"not queued"}
 println(unrelated.Body)
 var next []task
 for range t.Data {
  item,ok:=replace(t)
  if ok {next=append(next,item)}
 }
 return packageTasks(next)
}
func packageTasks(next []task)batch{
 return batch{Next:next}
}
func replace(t task)(task,bool){
 if len(t.Data)>1 {return task{Body:"rejected"},false}
 return stamp(t,end{}),true
}
func stamp(t task, v any) task {
 t.Body=v
 return t
}
func forward(t task)(task,bool){return replace(t)}
func filtered(t task) task{
 switch t.Body.(type){
 case start:
  next,ok:=forward(t)
  if !ok{next=task{}}
  return next
 }
 return task{}
}
func impossible(){println("fallback")}
func checked(t task) {
 _,ok:=t.Body.(start)
 if !ok{negative()}
}
func negative(){println("not start")}
func permissive(t task){
 if _,ok:=t.Body.(end);!ok{ println("also handles start") }
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestOther(t *testing.T){ checked(task{Body:false}) }
`)

	report := new(observe.Report)

	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})
	for _, plan := range report.Refactorings {
		if plan.Kind == design.NarrowState {
			verifyDispatch(t, plan)
			return
		}
	}

	t.Fatalf("no state proposal: %s", joinMessages(issues))
}

func verifyDispatch(t *testing.T, p observe.Refactoring) {
	t.Helper()

	r := map[string]observe.StateRoute{}
	for _, route := range p.Routes {
		r[route.Consumer.Name] = route
	}

	run := r["run"]
	if len(run.Production) != 2 || run.Unresolved || len(run.Rejected) > 0 ||
		!hasSpan(p.Removed, "impossible") {
		t.Fatalf(
			"lost closed switch or its dependencies: routes=%+v removed=%+v",
			p.Routes,
			p.Removed,
		)
	}

	verifyTransition(t, run, "follow", r["overwritten"], r["reused"])
	verifyTransition(t, r["filtered"], "forward")

	checked := r["checked"]
	if len(checked.RejectedTests) != 1 || checked.RejectedTests[0] != "bool" ||
		hasSpan(p.Removed, "negative") {
		t.Fatalf("missing test-only rejection: %+v removed=%+v", checked, p.Removed)
	}

	if len(r["permissive"].Rejected) != 1 || hasSpan(p.Removed, "permissive fallback") {
		t.Fatalf("lost a production rejection: %+v", p.Routes)
	}
}

func verifyTransition(
	t *testing.T,
	run observe.StateRoute,
	via string,
	overwritten ...observe.StateRoute,
) {
	t.Helper()

	for _, invalid := range overwritten {
		if invalid.Consumer.Name == "" || len(invalid.Transitions) != 0 {
			t.Errorf("missing consumer or stale output: %+v", invalid)
		}
	}

	if len(run.Transitions) != 1 {
		t.Fatalf("expected just the returned state: %+v", run)
	}

	move := run.Transitions[0]
	if !strings.HasSuffix(move.From, ".start") || !strings.HasSuffix(move.To, ".end") ||
		move.Write.Name != "stamp" || !hasSpan(move.Via, via) || !hasSpan(move.Via, "replace") {
		t.Fatalf("wrong path between handlers: %+v", move)
	}
}

func TestStateFamilyRequiresTheInvokedInterface(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{entry: runOptions, core: `package core
type Job struct { State any }
type Worker interface{ Handle(Job)Job; Name()string }
func Dispatch(w Worker,j Job) Job{return w.Handle(j)}
func Return(j Job)Job{return j}
`, lib: `package lib
import "example.com/sample/core"
type A struct{}
type B struct{}
type C struct{}
func(A)Name()string{return "A"}
func(B)Name()string{return "B"}
func(A)Handle(j core.Job) core.Job {
 switch j.State.(type) {
 case int:return core.Return(next(j))
 default:panic("bad task")
 }
}
func(B)Handle(j core.Job)core.Job{
 _,ok:=j.State.(bool)
 if !ok{return core.Job{State:false}}
 return core.Job{State:2}
}
func(C)Handle(j core.Job)core.Job{
 _,ok:=j.State.(int)
 if !ok{panic("different contract")}
 return j
}
func next(j core.Job)core.Job{
 j.State=true
 return j
}
func Run(){
 j:=core.Dispatch(A{},core.Job{State:1})
 println(core.Dispatch(B{},j).State)
 println(core.Dispatch(B{},core.Job{State:false}).State)
 println(C{}.Handle(j).State)
}
`, tests: `package lib
import (
 "testing"
 "example.com/sample/core"
)
func TestInvalid(t *testing.T) {
 defer func(){ if recover()==nil {t.Fatal()} }()
 A{}.Handle(core.Job{State:false})
}
`}).analyze(t)
	for _, p := range report.Refactorings {
		if len(p.Families) != 1 {
			continue
		}

		checkFamily(t, p)

		return
	}

	t.Fatal("no state family for core.Worker")
}

func checkFamily(t *testing.T, p observe.Refactoring) {
	t.Helper()

	g := p.Families[0]
	if !strings.HasSuffix(g.Method, "core.Worker.Handle") || len(g.Implementations) != 2 ||
		g.Consumers != 2 || g.Switches != 1 || g.FallbackLines == 0 || len(g.Invocations) != 1 {
		t.Fatalf("unrelated method or missing dispatch evidence: %+v", g)
	}

	checkRecipients(t, p.Routes)
}

func checkRecipients(t *testing.T, routes []observe.StateRoute) {
	t.Helper()

	matched := 0

	for _, r := range routes {
		switch {
		case strings.HasSuffix(r.Consumer.Name, ".A).Handle"):
			checkRecipient(t, r, "int", "bool")

			if len(r.RejectedTests) != 1 || r.RejectedTests[0] != "bool" {
				t.Fatalf("missed direct call to exported method: %+v", r)
			}
		case strings.HasSuffix(r.Consumer.Name, ".B).Handle"):
			checkRecipient(t, r, "bool", "int")
		default:
			continue
		}

		matched++
	}

	if matched != 2 {
		t.Fatalf("missing typed consumers: %+v", routes)
	}
}

func checkRecipient(t *testing.T, r observe.StateRoute, input, output string) {
	t.Helper()

	if !r.Unresolved || len(r.Production) != 1 || r.Production[0] != input ||
		len(r.Transitions) != 1 || r.Transitions[0].To != output {
		t.Fatalf("incorrect cross-package receiver or exit: %+v", r)
	}
}

func TestStateTypesSeparateLocalIdentities(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{entry: runOptions, lib: `package lib
type packet struct{ State any }
func Run(){
 type item struct{}
 p:=packet{State:[]item{}}
 first(p)
 second(p)
}
func first(p packet){type item struct{};_,ok:=p.State.([]item);println(ok)}
func second(p packet){type item struct{};_,ok:=p.State.([]item);println(ok)}
`}).analyze(t)
	for _, p := range report.Refactorings {
		if p.Kind == design.NarrowState {
			t.Fatalf("distinct local types were matched: %+v", p)
		}
	}
}
