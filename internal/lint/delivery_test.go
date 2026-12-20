package lint

import (
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const scheduler = `package core
import ("errors"; "slices")
type Job struct { Tag any; Tries int }
type Offer struct { Job Job; Err error }
func(j Job)Offer()Offer{return Offer{Job:j}}
type Result struct { More []Job }
type Worker interface { Plan() <-chan Offer; Process(Job) Result }
type loop struct { worker Worker; pending []Job; done chan Result }
func Start(w Worker) {
 l:=&loop{worker:w, done:make(chan Result,1)}
 l.work()
}
func (l *loop) work() {
 plans:=l.worker.Plan()
 for {
  select {
  case offer,ok:=<-plans:
   if !ok {return}
   if offer.Err!=nil {continue}
   l.add(offer.Job)
   for len(l.pending)>0 {
    l.take(&l.pending)
    result:=<-l.done
    for _,next:=range result.More {l.add(next)}
   }
  }
 }
}
func (l *loop) add(j Job){ l.pending=append(l.pending,j) }
func resolve(j Job)(Job,error){
 if j.Tries<0{return Job{},errors.New("invalid")}
 j.Tries++
 return j,nil
}
func (l *loop) take(q *[]Job) {
 j:=(*q)[0]
 *q=slices.Delete(*q,0,1)
 if j.Tries==0{j.Tries++;l.add(j);l.done<-Result{};return}
 go l.run(j)
}
func (l *loop) run(j Job){
 resolved,err:=resolve(j)
 if err!=nil{l.done<-Result{};return}
 l.done<-l.worker.Process(resolved)
}
func Stream(build func(func(Offer)))<-chan Offer{
 out:=make(chan Offer)
 go func(){
  defer close(out)
  build(func(x Offer){out<-x})
 }()
 return out
}
`

const workers = `package lib
import ("errors";"slices";"example.com/sample/core")
type Alpha struct{}
type Beta struct{}
type done struct{}
func Run(){ core.Start(Alpha{});core.Start(Beta{}) }
func(Alpha)Plan()<-chan core.Offer {
 return core.Stream(func(send func(core.Offer)){
  send(core.Offer{Err:errors.New("excluded")})
  send(core.Offer{Job:core.Job{Tag:1}})
 })
}
func(Alpha)Process(j core.Job) core.Result{
 switch j.Tag.(type){
 case int:return emit("second")
 case string:return emit(done{})
 case done:return core.Result{}
 default:unexpected();return core.Result{}
 }
}
func unexpected(){panic("unexpected job")}
func emit(v any)core.Result{return core.Result{More:slices.Concat([]core.Job{{Tag:v}})}}
func(Beta)Plan()<-chan core.Offer{
 return core.Stream(func(send func(core.Offer)){
  send(core.Job{Tag:(*done)(nil)}.Offer())
 })
}
func(Beta)Process(j core.Job) core.Result {
 _,ok:=j.Tag.(*done)
 if !ok{panic("unrecognized")}
 println(j.Tries)
 return core.Result{}
}
`

func TestQueueDeliverySeparatesWorkersAndFollowsFeedback(t *testing.T) {
	t.Parallel()
	issues, report := (branchFixture{entry: runOptions, core: scheduler, lib: workers}).analyze(t)

	alpha, beta := queueRoutes(t, report)
	for _, r := range []observe.StateRoute{alpha, beta} {
		if r.Unresolved || r.Delivery == nil || len(r.Rejected) > 0 ||
			!slices.Equal(r.Production, sortedNames(r.Accepts)) {
			t.Errorf("wrong queue proof %+v, evidence %+v", r, r.Delivery)
		}
	}

	if countQueueGuards(issues) != 2 || !strings.Contains(joinMessages(issues), "unexpected") {
		t.Errorf("want two blocking guards and the now-unused helper: %s", joinMessages(issues))
	}
}

func TestQueueFeedbackRequiresAnInput(t *testing.T) {
	t.Parallel()

	// Both workers start with an int. Only Alpha can enqueue a string.
	// Its float32 branch cannot produce anything without a first float32.
	lib := strings.NewReplacer(
		"Tag:(*done)(nil)", "Tag:1",
		"j.Tag.(*done)", "j.Tag.(int)",
		"case done:return", "case float32:return emit(false);case done:return",
	).Replace(workers)
	issues, report := (branchFixture{entry: runOptions, core: scheduler, lib: lib}).analyze(t)

	a, b := queueRoutes(t, report)
	if countQueueGuards(issues) != 2 || !slices.Equal(b.Production, []string{"int"}) ||
		!slices.Equal(a.Production, []string{"example.com/sample/lib.done", "int", "string"}) {
		t.Errorf(
			"mixed or unseeded transitions %v / %v, %s",
			a.Production,
			b.Production,
			joinMessages(issues),
		)
	}
}

func TestQueueDeliveryLimitKeepsGuard(t *testing.T) {
	t.Parallel()

	const send = "send(core.Offer{Job:core.Job{Tag:1}})"

	lib := strings.Replace(workers, send, strings.Repeat(send+"\n", 400), 1)
	issues, report := (branchFixture{entry: runOptions, core: scheduler, lib: lib, maxStates: 1}).analyze(
		t,
	)

	a, _ := queueRoutes(t, report)
	if !a.Unresolved || a.Delivery == nil ||
		!slices.ContainsFunc(
			a.Delivery.Blocked,
			func(x observe.StateOrigin) bool { return x.Reason == "analysis limit" },
		) ||
		strings.Contains(joinMessages(issues), "the default case is unreachable") {
		t.Errorf(
			"incomplete input set authorized an edit: %+v, %s",
			a.Delivery,
			joinMessages(issues),
		)
	}
}

func TestQueueProducerField(t *testing.T) {
	t.Parallel()

	const lib = `package lib
type Job struct{Tag any}
type Config[T any] struct { Build func(T) Job }
type Payload struct{Tag any}
func(p Payload)job()Job{return Job{Tag:p.Tag}}
type Envelope struct{Decoy any;Payload}
func fixed[T any](T)Job{return Job{Tag:1}}
func makeBuilder(tag int)func(int)Job{return func(int)Job{return Job{Tag:tag}}}
var shared=makeBuilder(2)
func(c Config[T]) next(v T)Job{return c.Build(v)}
func change(c *Config[int]) { c.Build=func(int)Job{return Job{}} }
func Run(){
 tag:=1
 cfg:=Config[int]{Build:func(int)Job{return Job{Tag:tag}}}
 ch:=make(chan Job,1)
 ch<-cfg.next(2)
 handle(<-ch)
}
func handle(j Job){
 if _,ok:=j.Tag.(int);!ok{panic("bad tag")}
}
`
	for _, tc := range []struct {
		edit string
		want int
	}{
		{"", 1},
		{"cfg.Build=shared;", 1},
		{"cfg.Build=fixed[int];", 1},
		{"shared=func(int)Job{return Job{}};cfg.Build=shared;", 0},
		{"cfg.Build=func(int)Job{return Job{}};", 0},
		{"change(&cfg);", 0},
		{"other:=Config[Envelope]{Build:Envelope.job};ch<-other.next(Envelope{1,Payload{false}});handle(<-ch);", 0},
	} {
		f := branchFixture{entry: runOptions, lib: strings.Replace(lib, "ch<-", tc.edit+"ch<-", 1)}

		issues, _ := f.analyze(t)
		if got := countQueueGuards(issues); got != tc.want {
			t.Errorf("%s got %d guards, want %d, %s", tc.edit, got, tc.want, joinMessages(issues))
		}
	}
}

func TestSingleQueueHandler(t *testing.T) {
	t.Parallel()

	const lib = `package lib
type Job struct{Tag any}
func Run(){ch:=make(chan Job,1);go func(){ch<-Job{Tag:2}}(); handle(<-ch)}
func handle(j Job){
 if _,ok:=j.Tag.(int);!ok{panic("bad tag")}
}
`
	for _, tc := range []struct {
		body string
		want int
	}{
		{"", 1},
		{"handle(Job{})", 0},
		{"var j Job;for i:=range 2{j.Tag=i};handle(j)", 1},
		{"var j Job;for i:=range len(t.Name()){j.Tag=i};handle(j)", 0},
		{"n:=func()int{return 1}();cs:=make([]chan Job,n);bad:=make(chan Job,1);bad<-Job{};cs[0]=bad;handle(<-cs[0])", 0},
		{"ch := make(chan Job,1);ch<-Job{Tag:3}; handle(<-ch)", 1},
		{"jobs:=[]Job{{Tag:1}};t.Log(jobs);handle(jobs[0])", 1},
		{"jobs:=[]Job{{Tag:1}};for i:=range jobs{handle(jobs[i:i+1][0])}", 1},
		{"jobs:=make([]Job,0,1);handle(jobs[:cap(jobs)][0])", 0},
		{"jobs:=noisy{{Tag:1}};t.Log(jobs);handle(jobs[0])", 0},
	} {
		f := branchFixture{entry: runOptions, lib: lib}
		if tc.body != "" {
			f.tests = `package lib
import "testing"
type noisy []Job
func (j noisy)String()string{j[0].Tag=false;return "changed"}
func TestInput(t *testing.T){` + tc.body + "}\n"
		}

		issues, report := f.analyze(t)
		if n := countQueueGuards(issues); n != tc.want {
			t.Errorf("%s got %d guards, want %d, %s", tc.body, n, tc.want, joinMessages(issues))
		}

		for _, p := range report.Refactorings {
			if p.Target.Name == "Job.Tag" {
				t.Error("one consumer does not need a state family proposal")
			}
		}
	}
}

func TestQueueCheckedBatch(t *testing.T) {
	t.Parallel()

	const ship = "ship(&b)"

	const lib = `package lib
import "errors"
type Job struct{Tag any}
type Batch struct{Jobs []Job; Meta int}
var broken bool
func read()(Job,error){
 if broken{return Job{},errors.New("bad job")}
 return Job{Tag:1},nil
}
func batch()(Batch,error){
 j,err:=read()
 return Batch{Jobs:[]Job{j}},err
}
func plan()(Batch,error){
 b,err:=batch()
 b.Meta++
 return b,err
}
func Run(){broken=true;deliver();broken=false;deliver()}
func deliver(){
 b,err:=plan()
 if errors.Join(nil,err)!=nil{return}
 ship(&b)
}
func ship(b *Batch){for _,job:=range b.Jobs{handle(job)}}
func handle(j Job){if _,ok:=j.Tag.(int);!ok{panic("bad")}}
`
	for _, tc := range []struct {
		from, to string
		want     int
	}{
		{"", "", 1},
		{"if errors.Join", "err=nil;if errors.Join", 0},
		{"if errors.Join(nil,err)", "es:=[]error{err};es[0]=nil;if errors.Join(es...)", 0},
		{ship, "b.Jobs[0].Tag=nil;ship(&b)", 0},
		{ship, "copy:=b;copy.Jobs[0].Tag=nil;ship(&b)", 0},
		{ship, "copy:=b;copy.Jobs=[]Job{{}};b=copy;ship(&b)", 0},
		{ship, "copy:=b;copy.Jobs=[]Job{{}};println(len(copy.Jobs));ship(&b)", 1},
	} {
		f := branchFixture{entry: runOptions, lib: strings.Replace(lib, tc.from, tc.to, 1)}

		issues, _ := f.analyze(t)
		if got := countQueueGuards(issues); got != tc.want {
			t.Errorf("%s got %d guards, want %d, %s", tc.to, got, tc.want, joinMessages(issues))
		}
	}
}

func countQueueGuards(issues []Issue) int {
	n := 0

	for _, issue := range issues {
		if (issue.Kind == redundantConditionKind || issue.Kind == "redundant_default") &&
			strings.Contains(issue.Message, "queued") {
			n++
		}
	}

	return n
}

func sortedNames(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)

	return out
}

func queueRoutes(t *testing.T, report *observe.Report) (observe.StateRoute, observe.StateRoute) {
	t.Helper()

	var alpha, beta observe.StateRoute

	for _, p := range report.Refactorings {
		if p.Target.Name != "Job.Tag" {
			continue
		}

		for _, r := range p.Routes {
			switch {
			case strings.HasSuffix(r.Consumer.Name, ".Alpha).Process"):
				alpha = r
			case strings.HasSuffix(r.Consumer.Name, ".Beta).Process"):
				beta = r
			}
		}
	}

	if alpha.Consumer.Name == "" || beta.Consumer.Name == "" {
		t.Fatalf("missing route %+v", report.Refactorings)
	}

	return alpha, beta
}

func TestQueueDeliveryRetainsPossibleRejections(t *testing.T) {
	t.Parallel()

	const (
		errCheck = "if offer.Err!=nil"
		attempt  = "j:=(*q)[0]"
		add      = "l.add(offer.Job)"
		pop      = "*q=slices.Delete(*q,0,1)"
		take     = attempt + "\n " + pop
	)
	// Keep the helper declarations local to the fault that uses them.
	// An unrelated global pointer alone could prevent a proof.
	const (
		resolver = `
type Resolver interface{Resolve(Job)(Job,error);Ready()}
type Good struct{}
func (Good)Ready(){}
func (Good)Resolve(j Job)(Job,error){return j,nil}
type Base struct{}
func (Base)Resolve(j Job)(Job,error){return Job{Tag:false},nil}
type Wrapped struct{Base}
func (Wrapped)Ready(){}
var resolvers=[]Resolver{Wrapped{},Good{}}
`
		setup = "\nvar First, Second Worker\n"
	)

	base := strings.Replace(scheduler, "pending []Job", "pending,scratch []Job", 1) + setup
	lib := strings.Replace(
		workers,
		"func Run(){",
		"func Run(){core.First=Alpha{};core.Second=Beta{};",
		1,
	)

	for _, tc := range []struct{ name, from, to, helper string }{
		{"retry changes state", "j.Tries++;l.add(j)", "j.Tries++;j.Tag=nil;l.add(j)", ""},
		{"resolver overwrites tag", "j.Tries++\n return j,nil", "j.Tag=false;return j,nil", ""},
		{"injected continuation", "l.add(next)", "l.add(next);l.add(Job{})", ""},
		{"closed channel", "if !ok {return}", "if !ok {l.add(offer.Job)}", ""},
		{"overwritten error", errCheck, "offer.Err=nil;if offer.Err!=nil", ""},
		{"mutated array sibling", errCheck, "xs:=[]Offer{offer};xs[0].Err=nil;offer=xs[0];if offer.Err!=nil", ""},
		{"overwritten sibling", errCheck, "var tmp Offer;tmp.Job=offer.Job;tmp.Err=nil;offer=tmp;if offer.Err!=nil", ""},
		{"closed inner channel", errCheck, "inner:=make(chan Offer);close(inner);offer=<-inner;if offer.Err!=nil", ""},
		{"promoted result", "return j,nil", "return resolvers[j.Tries%2].Resolve(j)", resolver},
		{"shared channel", "func Start(w Worker) {", "var output=make(chan Result,1)\nfunc Start(w Worker) {\n l2:=&loop{worker:w,done:output};l2.work()", ""},
		{"borrow after removal", take, "borrow:=*q;" + pop + ";j:=borrow[0]", ""},
		{"clone of stale view", take, "borrow:=*q;" + pop + ";j:=slices.Clone(borrow)[0];j.Tries=1", ""},
		{"append from stale view", take, "borrow:=*q;" + pop + ";j:=append([]Job(nil),borrow...)[0];j.Tries=1", ""},
		{"overwritten clone", add, "items:=slices.Clone([]Job{offer.Job});items[0].Tag=nil;l.add(items[0])", ""},
		{"overwritten concat", add, "items:=slices.Concat([]Job{offer.Job});items[0].Tag=nil;l.add(items[0])", ""},
		{"overwritten append", add, "items:=append([]Job(nil),offer.Job);items[0].Tag=nil;l.add(items[0])", ""},
		{"previous iteration", take, "var prev []Job;var j Job;for {old:=*q;println(len(old));if prev!=nil{j=prev[0];j.Tries=1;break};" + pop + ";prev=old}", ""},
		{"global alias", take, "current=l;old:=*q;via();j:=old[0];j.Tries=1", `var current *loop;func via(){erase()};func erase(){q:=&current.pending; *q=slices.Delete(*q,0,1)}`},
		{"element alias", attempt, "a:=&(*q)[0];a.Tag=nil;" + attempt, ""},
		{"reused storage", attempt, "a:=append((*q)[:0],Job{});println(len(a));" + attempt, ""},
		{"clear before dispatch", attempt, "(*q)[0]=Job{};" + attempt, ""},
		{"generic overwrite", "plans:=l.worker.Plan()", "plans:=l.worker.Plan();overwrite(l,&loop{worker:First,done:make(chan Result,1)})", "func overwrite[T any](dst,src *T){*dst=*src}"},
		{"borrowed field", add, "l.add(offer.Job);l.scratch=l.pending[:0];l.scratch=append(l.scratch,Job{Tries:1})", ""},
		{"borrowed backing", add, "l.scratch=make([]Job,1);l.pending=l.scratch[:0];l.add(offer.Job);l.scratch[0].Tag=nil", ""},
		{"receive view", "result:=<-l.done", "result:=<-view(l.done);if len(result.More)>0{result.More[0].Tag=nil}", "func view(x chan Result)<-chan Result{return x}"},
		{"changed capture", "l.done<-l.worker.Process(resolved)", "get:=func()Job{return resolved};resolved.Tag=nil;l.done<-l.worker.Process(pull(get))", "func pull(get func()Job)Job{return get()}"},
		{"other runner", "plans:=l.worker.Plan()", "other:=&loop{worker:Second};plans:=other.worker.Plan()", ""},
		{"replacement", add, "l.add(offer.Job);l.worker=First", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			core := strings.Replace(base, tc.from, tc.to, 1)
			if core == base {
				t.Fatal("missing replacement")
			}

			core += "\n" + tc.helper + "\n"
			_, report := (branchFixture{entry: runOptions, core: core, lib: lib}).analyze(t)

			r, _ := queueRoutes(t, report)
			if !r.Unresolved && len(r.Rejected)+len(r.RejectedTests) == 0 {
				t.Fatalf(
					"an invalid message was excluded, production %v tests %v",
					r.Production,
					r.Tests,
				)
			}
		})
	}
}

func TestQueueBypasses(t *testing.T) {
	t.Parallel()

	for _, extra := range []string{
		"Alpha{}.Process(core.Job{})",
		"f:=Alpha{}.Process;f(core.Job{})",
		"var w core.Worker=Alpha{};f:=w.Process;f(core.Job{})",
		"core.Worker.Process(Alpha{},core.Job{})",
		"core.Start(Foreign{})",
		"startAs(Foreign{})",
		"reflect.ValueOf(Alpha{}).MethodByName(\"Process\").Call([]reflect.Value{reflect.ValueOf(core.Job{})})",
		"j,e:=stale();if e==nil{Alpha{}.Process(j)}",
		"j,e:=mutated();if e==nil{Alpha{}.Process(j)}",
		"j:=core.Job{Tag:1};defer check(&j);j.Tag=false",
		"j:=core.Job{Tag:1};ready:=make(chan struct{});go wait(&j,ready);j.Tag=false;close(ready)",
		"j:=core.Job{Tag:1};p:=alias(&j);j.Tag=false;Alpha{}.Process(*p)",
		"j:=core.Job{Tag:1};ch:=make(chan *core.Job,1);ch<-&j;j.Tag=false;Alpha{}.Process(*<-ch)",
		"j:=core.Job{Tag:1};p:=&j;if j.Tries>0{p=&core.Job{Tag:2}};j.Tag=false;Alpha{}.Process(*p)",
		"j:=core.Job{Tag:1};type ptr *core.Job;p:=ptr(&j);j.Tag=false;Alpha{}.Process(*p)",
	} {
		lib := workers + `
type Foreign struct{Alpha}
func alias(p *core.Job)*core.Job{return p}
func (Foreign)Plan()<-chan core.Offer{return Beta{}.Plan()}
func startAs[T core.Worker](v T){core.Start(v)}
func pair(first bool)(core.Job,error){if first{return core.Job{Tag:false},errors.New("bad")};return core.Job{Tag:1},nil}
func stale()(core.Job,error){
 prev:=core.Job{Tag:1}
 for i:=0;;i++{next,err:=pair(i==0);if i>0{return prev,err};prev=next}
}

func mutated()(core.Job,error){
 prev:=core.Job{Tag:1}
 for i:=0;;i++{next,err:=pair(i==0);if i>0{prev.Tries++;return prev,err};prev=next}
}
`

		tests := `package lib
import ("testing";"example.com/sample/core")
func TestBypass(t *testing.T){` + extra + `}
`
		if strings.Contains(extra, "check(&j)") {
			tests += "func check(p *core.Job){Alpha{}.Process(*p)}\n"
		}

		if strings.Contains(extra, "wait(&j") {
			tests += "func wait(p *core.Job,ready chan struct{}){<-ready;Alpha{}.Process(*p)}\n"
		}

		if !strings.Contains(extra, "core.") {
			tests = strings.Replace(tests, ";\"example.com/sample/core\"", "", 1)
		}

		if strings.Contains(extra, "reflect.") {
			tests = strings.Replace(tests, "import (", "import (\"reflect\";", 1)
		}

		checkQueueBypass(t, lib, tests)
	}
}

func checkQueueBypass(t *testing.T, lib, tests string) {
	t.Helper()
	issues, report := (branchFixture{entry: runOptions, core: scheduler, lib: lib, tests: tests}).analyze(
		t,
	)

	r, _ := queueRoutes(t, report)
	if !r.Unresolved && len(r.RejectedTests) == 0 {
		t.Errorf(
			"missed %s, production %v tests %v, %d guards",
			tests,
			r.Production,
			r.Tests,
			countQueueGuards(issues),
		)
	}
}

func TestQueueTestInitializer(t *testing.T) {
	t.Parallel()

	const tests = `package lib
import "example.com/sample/core"
var early=Alpha{}.Process(core.Job{})
`

	_, report := (branchFixture{entry: runOptions, core: scheduler, lib: workers, tests: tests}).analyze(
		t,
	)

	r, _ := queueRoutes(t, report)
	if len(r.Rejected) != 0 || !slices.Equal(r.RejectedTests, []string{"nil"}) {
		t.Errorf("test-only rejection misattributed %+v", r)
	}
}

func TestIndirectQueueCalls(t *testing.T) {
	t.Parallel()

	const invoke = "invoke[core.Job](Alpha{},core.Job{})"

	for _, tc := range []struct{ name, decl, call string }{
		{"generic call", "func invoke[T any](w handler[T],x T){w.Process(x)}", invoke},
		{"generic method value", "func invoke[T any](w handler[T],x T){f:=w.Process;f(x)}", invoke},
		{"generic method expression", "func invoke[T any](w handler[T],x T){handler[T].Process(w,x)}", invoke},
		{"generic receiver", "type adapter[T any]struct{ w handler[T] };func (a adapter[T])run(x T){a.w.Process(x)}", "adapter[core.Job]{Alpha{}}.run(core.Job{})"},
		{"mock exit", "type mock struct{testing.TB};func(mock)Fatal(...any){};func bad()(core.Job,error){return core.Job{},errors.New(\"bad\")}", `j,err:=bad();if err!=nil{var m testing.TB=mock{t};f:=m.Fatal;f(err)};Alpha{}.Process(j)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tests := `package lib
import ("testing";"example.com/sample/core")
type handler[T any] interface{Process(T)core.Result}
` + tc.decl + "\nfunc TestBypass(t *testing.T){" + tc.call + "}\n"
			if strings.Contains(tc.decl, "errors.New") {
				tests = strings.Replace(tests, "import (", "import (\"errors\";", 1)
			}

			checkQueueBypass(t, workers, tests)
		})
	}
}

func TestQueuePromotedPointerReceiver(t *testing.T) {
	t.Parallel()

	lib := strings.NewReplacer("func(Alpha)Process", "func(*Alpha)Process", "core.Start(Alpha{})", "core.Start(&Alpha{})").
		Replace(workers) +
		`
type Foreign struct{Alpha}
func (*Foreign)Plan()<-chan core.Offer{return Beta{}.Plan()}
func startAs[T any](v *T){core.Start(any(v).(core.Worker))}
type sender[T any]struct{}
func (sender[T]) Init(){core.Start(any(new(T)).(core.Worker))}
`
	for _, call := range []string{
		"startAs(&Foreign{})",
		"enter:=startAs[Foreign];enter(&Foreign{})",
		"var s interface{Init()}=sender[Foreign]{};s.Init()",
	} {
		checkQueueBypass(
			t,
			lib,
			"package lib\nimport \"testing\"\nfunc TestForeign(t *testing.T){"+call+"}",
		)
	}
}

func TestQueueExternalDispatch(t *testing.T) {
	t.Parallel()
	checkQueueBypass(t, workers, `package lib
import ("testing";"text/template";"io";"example.com/sample/core")
func TestRender(t *testing.T){
 _=template.Must(template.New("job").Parse("{{.W.Process .J}}")).Execute(io.Discard,struct{W Alpha;J core.Job}{})
}
`)
}

func TestQueueSummaryReplaysEvidence(t *testing.T) {
	t.Parallel()

	f := branchFixture{entry: runOptions, lib: `package lib
type Job struct{Tag any}
type Resolver interface{Resolve(Job)Job}
type pipe struct{}
func(pipe) Resolve(j Job)Job{ch:=make(chan Job,1);ch<-j;return <-ch}
var v Resolver=pipe{}
func Run(){a:=v.Resolve(Job{Tag:1});one(a);two(a)}
func one(j Job){if _,ok:=j.Tag.(int);!ok{panic("bad")}}
func two(j Job){if _,ok:=j.Tag.(int);!ok{panic("bad")}}
`}

	issues, report := f.analyze(t)
	if countQueueGuards(issues) != 2 {
		t.Fatalf("missing guard after replay %v", issues)
	}

	for _, cut := range report.Removals {
		if cut.Delivery != nil && len(cut.Delivery.Through) < 2 {
			t.Errorf("missing transfer evidence %+v", cut)
		}
	}
}

func TestQueueInputDuringPackageInitialization(t *testing.T) {
	t.Parallel()

	const (
		start = `
type Source interface{Resolve()(core.Job,error)}
type Initial struct{}
func (Initial) Resolve()(core.Job,error){return core.Job{Tag:false},sentinel}
func read(s Source) int{if j,e:=s.Resolve();e==nil{Alpha{}.Process(j)};return 0}
var early=read(Initial{})
`
		initErr = "\nvar sentinel=errors.New(\"bad\")\n"
	)
	for _, tc := range []struct {
		code string
		want int
	}{
		{start + initErr, 1},
		{initErr + start, 2},
	} {
		f := branchFixture{entry: runOptions, core: scheduler, lib: workers + tc.code}

		issues, _ := f.analyze(t)
		if got := countQueueGuards(issues); got != tc.want {
			t.Errorf("initialization order produced %d guards, want %d", got, tc.want)
		}
	}
}
