package lint

import (
	"path/filepath"
	"slices"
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

	issues := lintInDir(t, dir)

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

func statePlan(t *testing.T, report *observe.Report, field string) observe.Refactoring {
	t.Helper()

	plans := report.Refactorings
	if len(plans) != 1 || plans[0].Kind != design.NarrowState || plans[0].Target.Name != field {
		t.Fatalf("expected one state proposal for %s, got %+v", field, plans)
	}

	return plans[0]
}

func handlerRoute(t *testing.T, plan observe.Refactoring, suffix string) observe.StateRoute {
	t.Helper()

	for _, route := range plan.Routes {
		if strings.HasSuffix(route.Consumer.Name, suffix) {
			return route
		}
	}

	t.Fatalf("missing handler %s in %+v", suffix, plan.Routes)

	return observe.StateRoute{}
}

func TestStateTypesSeparateProducerAndConsumerEvidence(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{entry: "lib.Send(); lib.Receive()", lib: `package lib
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
 type item struct{}
 sameField(other{Data:stop{"unrelated"}})
 localType(other{Data:[]item{}})
}
func sameField(p other){_,ok:=p.Data.(stop);println(ok)}
// These two local item types have the same spelling but distinct identities.
func localType(p other){type item struct{};_,ok:=p.Data.([]item);println(ok)}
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
`, tests: `package lib
import "testing"
func TestOther(t *testing.T){ p:=makePacket(false);relay(p.Data);inspect(packet{Data:false}) }
`}).analyze(t)

	p := statePlan(t, report, "packet.Data")
	if len(p.Variants) != 2 || len(p.Tests) == 0 || len(p.Limits) == 0 {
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

	plan := statePlan(t, report, "Job.State")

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
}

func TestTypeDispatchUsesCurrentCallers(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{entry: "lib.Serve()", lib: `package lib
type task struct { Body any }
type start struct{}
type end struct{}
func Serve() {
 run(task{Body:start{}})
 run(task{Body:end{}})
 checked(task{Body:start{}})
 permissive(task{Body:start{}})
 permissive(task{Body:end{}})
}
func run(t task) {
 switch t.Body.(type){
 case start: println("start")
 case end: println("end")
 default: impossible()
 }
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
`, tests: `package lib
import "testing"
func TestOther(t *testing.T){ checked(task{Body:false}) }
`}).analyze(t)

	p := statePlan(t, report, "task.Body")
	run := handlerRoute(t, p, "run")
	checked := handlerRoute(t, p, "checked")
	permissive := handlerRoute(t, p, "permissive")

	if len(run.Production) != 2 || run.Unresolved || len(run.Rejected) > 0 ||
		!slices.Equal(checked.RejectedTests, []string{"bool"}) || len(permissive.Rejected) != 1 {
		t.Fatalf("wrong production or test inputs: %+v", p.Routes)
	}

	if !slices.Equal(spanNames(p.Removed), []string{"run fallback", "impossible"}) {
		t.Fatalf("only the closed switch and its helper can be removed: %+v", p.Removed)
	}
}

func TestStateRoutesSeparateInterfaceReceivers(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{entry: runOptions, core: `package core
type Job struct { State any }
type Worker interface{ Handle(Job)Job; Name()string }
func Dispatch(w Worker,j Job) Job{return w.Handle(j)}
`, lib: `package lib
import "example.com/sample/core"
type A struct{}
type B struct{}
type C struct{}
func(A)Name()string{return "A"}
func(B)Name()string{return "B"}
func(A)Handle(j core.Job) core.Job {
 switch j.State.(type) {
 case int:return next(j)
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

	p := statePlan(t, report, "Job.State")
	a := handlerRoute(t, p, ".A).Handle")
	b := handlerRoute(t, p, ".B).Handle")

	if !slices.Equal(a.Production, []string{"int"}) ||
		!slices.Equal(b.Production, []string{"bool"}) ||
		!slices.Equal(a.RejectedTests, b.Production) ||
		len(b.RejectedTests) != 0 {
		t.Fatalf("receiver inputs were mixed: %+v", p.Routes)
	}

	if !a.Unresolved || !b.Unresolved || len(p.Removed) != 0 {
		t.Fatalf("an open dispatch cannot justify removing a fallback: %+v", p)
	}
}
