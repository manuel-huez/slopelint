package lint

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/design"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const workflowErrorStep = "check error"

func TestRepeatedWorkflowAcrossConcreteStatesAndHelpers(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "core", "queue.go"), `package core
type Ticket struct {
 State any
 Cursor string
 Attempts int
}
func Missing(t *Ticket)(int,error) { return len(t.Cursor),nil }
func Queue(t *Ticket)error { println(t.Attempts); return nil }
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import (
 "example.com/sample/core"
 "example.com/sample/post"
 "example.com/sample/rail"
 "example.com/sample/sea"
)
func main(){
 t:=&core.Ticket{}
 post.Worker{}.Run(t)
 rail.Worker{}.Run(t)
 sea.Worker{}.Run(t)
}
`)

	const code = `package ROUTE
import "example.com/sample/core"
type Worker struct{}
type Ready struct{ Apply func(int) }
type Waiting struct{ Request int }
func (w Worker) Run(t *core.Ticket) error {
 switch state:=t.State.(type) {
 case Ready:
  return w.process(t,state)
 default:
  return nil
 }
}
func (w Worker) process(t *core.Ticket, s Ready) error {
 missing,err:=core.Missing(t)
 if err!=nil {return FAIL}
 request:=BUILD(missing)
 s.Apply(request)
 return w.finish(t,request)
}
func BUILD(n int) int { return n OFFSET }
func (Worker) finish(t *core.Ticket, request int) error {
 t.Cursor=""
 t.Attempts=0
 t.State=Waiting{Request:request}
 return core.Queue(t)
}
`
	for i, name := range []string{"post", "rail", "sea"} {
		source := strings.NewReplacer(
			"ROUTE", name, "BUILD", name+"Request",
			"FAIL", []string{"err", "nil", "err"}[i],
			"OFFSET", []string{"+1", "*2", "-4"}[i],
		).Replace(code)
		writeFile(t, filepath.Join(dir, name, "run.go"), source)
	}

	analyze := func() []observe.Refactoring {
		t.Helper()

		report := new(observe.Report)
		issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})

		var plans []observe.Refactoring

		for _, p := range report.Refactorings {
			if p.Kind == design.RepeatedWorkflow {
				plans = append(plans, p)
			}
		}

		if len(plans) != 1 || RuleSeverity(plans[0].Kind) != SeverityWarning ||
			!strings.Contains(joinMessages(issues), "ordered steps") {
			t.Fatalf(
				"want one workflow warning, got %d plans, diagnostics %s",
				len(plans),
				joinMessages(issues),
			)
		}

		return plans
	}

	plans := analyze()
	if !reflect.DeepEqual(plans, analyze()) {
		t.Fatal("workflow changed on repeat analysis")
	}

	checkWorkflowPlan(t, plans[0])
}

func checkWorkflowOrder(t *testing.T, p observe.Refactoring, stages, variants []string) {
	t.Helper()

	steps := strings.Join(p.Steps, "\n")
	for _, stage := range stages {
		_, tail, ok := strings.Cut(steps, stage)
		if !ok {
			t.Fatalf("missing or misplaced %q in %v", stage, p.Steps)
		}

		steps = tail
	}

	details := strings.Join(p.Differences, "\n")
	for _, variant := range variants {
		if !strings.Contains(details, variant) {
			t.Fatalf("missing %q in %v", variant, p.Differences)
		}
	}
}

func checkWorkflowPlan(t *testing.T, p observe.Refactoring) {
	t.Helper()
	checkWorkflowOrder(
		t,
		p,
		[]string{
			".State",
			"core.Missing",
			workflowErrorStep,
			"clear .Cursor",
			"clear .Attempts",
			"set .State",
			"core.Queue",
		},
		[]string{
			"post.Ready",
			"rail.Ready",
			"sea.Ready",
			"postRequest",
			"railRequest",
			"seaRequest",
			"callback",
			"on error return nil",
			"finish",
		},
	)

	if p.AddedLines == 0 || p.RemovedLines == 0 || p.NetLines != p.RemovedLines-p.AddedLines ||
		len(p.Limits) == 0 || len(p.Evidence) == 0 {
		t.Fatalf("missing sharing costs or risks: %+v", p)
	}

	checkWorkflowSources(t, p)
}

func checkWorkflowSources(t *testing.T, p observe.Refactoring) {
	t.Helper()

	// Each duplicate contributes the two calls and three assignments
	// in its own package, never the positions of an imported package.
	const duplicateLines = 10
	if p.RemovedLines != duplicateLines {
		t.Fatalf("got %d distinct repeated lines in %v", p.RemovedLines, p.Removed)
	}

	for _, span := range p.Removed {
		dir, file := filepath.Split(span.Start.Filename)
		if span.Lines != 1 || file != "run.go" ||
			!strings.Contains(span.Name, "/"+filepath.Base(dir)+".") ||
			strings.Contains(span.Name, "Request(") {
			t.Fatalf("wrong source package or counted unique work: %+v", span)
		}
	}
}

func TestWorkflowRejectsUnrelatedAndOutOfOrderEffects(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Run(&lib.Record{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Record struct{ A,B,C,D,X,Y,Z,H,I,J int; Flag bool }
func Run(t *Record) {
 pathA(t); pathB(t); reverseA(t); reverseB(t); shareA(t); shareB(t); freshA(t); freshB(t); first(t); second(t); twiceA(t); twiceB(t); unrelatedA(t,&Record{}); unrelatedB(t,&Record{}); exprA(t); exprB(t)
}
func clone(t *Record)*Record{return t}
func exprA(t *Record){write(read(clone(t)))}
func exprB(t *Record){write(read(clone(t)))}
func read(t *Record) *Record{return t}
func write(t *Record){println(t.X)}
func audit(t *Record){println(t.B)}
func unrelatedA(t,other *Record){
 audit(t)
 _=read(t)
 token:=read(other)
 write(token)
}
func unrelatedB(t,other *Record){
 audit(t)
 _=read(t)
 token:=read(other)
 write(token)
}
func load(t *Record)int{return t.X}
func partA(t *Record)int{return load(t)}
func partB(t *Record)int{return load(t)}
func save(x int){println(x)}
func twiceA(t *Record){
 begin(t)
 x:=partA(t)
 _=partA(&Record{})
 save(x)
}
func twiceB(t *Record){
 begin(t)
 _=partB(t)
 x:=partB(&Record{})
 save(x)
}
func begin(t *Record) { println(t.Flag) }
func end(t *Record) { println(t.X) }
func pathA(t *Record){ begin(t); split(t) }
func pathB(t *Record){ begin(t); together(t) }
func split(t *Record){ if t.Flag { t.A=0 } else { t.B=0 };end(t) }
func together(t *Record){ t.A=0;t.B=0;end(t) }
func reverseA(t *Record){ begin(t); forward(t) }
func reverseB(t *Record){ begin(t); backward(t) }
func forward(t *Record){ t.X=0;t.Y=0;t.Z=0;end(t) }
func backward(t *Record){ t.Z=0;t.Y=0;t.X=0;end(t) }
func shareA(t *Record){ begin(t); t.H=0;t.I=0;t.J=0; shared(t) }
func shareB(t *Record){ begin(t); t.H=0;t.I=0;t.J=0; shared(t) }
func shared(t *Record){ t.C=0;t.D=0;end(t) }
func freshA(t *Record){ begin(t); makeA(t) }
func freshB(t *Record){ begin(t); makeB(t) }
func makeA(t *Record){ end(&Record{X:t.X,Y:t.Y,Z:t.Z}) }
func makeB(t *Record){ end(&Record{X:t.X,Y:t.Y,Z:t.Z}) }
func first(t *Record){begin(t); if firstHalf(t){end(t)}}
func second(t *Record){begin(t); if secondHalf(t){end(t)}}
func firstHalf(t *Record) bool{if t.Flag { t.C=0;t.D=0;return false };return true}
func secondHalf(t *Record) bool{if t.Flag { t.C=0;t.D=0;return true };return true}
`)

	for _, issue := range lintInDir(t, dir) {
		if issue.Kind == design.RepeatedWorkflow {
			t.Fatalf(
				"combined incompatible paths, reversed effects or one shared implementation: %s",
				issue.Message,
			)
		}
	}
}

func TestWorkflowTracksNestedBatchAndItemLoops(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Batch(lib.Job{});lib.Item(lib.Job{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Job struct { Input, Previous, Output []int; State any }
type BatchRead struct{ ID int }
type ItemRead struct{ ID int }
func windows(in []int) []int {return append([]int{},in...)}
func enqueue(queue []Job, reads []int) []Job {println(len(reads)); return queue}
func requests(values []int)([]int,error){ return values,nil }
func request(item int)(int,error){return item,nil}
func Batch(j Job)([]Job,error) {
 gaps:=windows(j.Input)
 items,err:=requests(gaps)
 if err!=nil {return nil,err}
 var queue []Job
 for _,item:=range items {
   queue=append(queue,batchNext(j,&BatchRead{item}))
 }
 return enqueue(queue,j.Input),nil
}
func batchNext(j Job, read *BatchRead) Job {
 j.Input=nil
 j.Previous=nil
 j.Output=[]int{read.ID}
 j.State=read
 return j
}
func Item(j Job)([]Job,error) {
 var queue []Job
 for _,window:=range windows(j.Input) {
  for i:=0;i<window;i++ {
    next,err:=itemNext(j,&ItemRead{i})
    if err!=nil{return nil,err}
    queue=append(queue,next)
  }
 }
 return enqueue(queue,j.Input),nil
}
func itemNext(j Job, read *ItemRead)(Job,error) {
 id,err:=request(read.ID)
 if err!=nil{return Job{},err}
 j.Input=nil
 j.Previous=nil
 j.Output=[]int{id}
 j.State=read
 return j,nil
}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, p := range report.Refactorings {
		if p.Kind != design.RepeatedWorkflow {
			continue
		}

		checkWorkflowOrder(
			t,
			p,
			[]string{
				"windows",
				"clear .Input",
				"clear .Previous",
				"set .Output",
				"set .State",
				"append",
				"enqueue",
			},
			[]string{
				"batchNext",
				"itemNext",
				"loop",
				workflowErrorStep,
				".requests ",
				".request ",
				"BatchRead",
				"ItemRead",
			},
		)

		return
	}

	t.Fatal("no workflow for state transitions in different loop nests")
}

func TestWorkflowWithoutMutableState(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(lib.Order{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Order struct{ ID int }
type Draft struct{ ID int }
func rollback(o Order){println(o.ID)}
func Serve(o Order){ local(o); remote(o); other(o) }
func inspect(o Order){println(o.ID)}
func prepare(o Order)(Draft,error){return Draft{o.ID},nil}
func save(d Draft){println(d.ID)}
func local(o Order) { inspect(o); disk(o) }
func remote(o Order) { inspect(o); network(o) }
func other(o Order) { inspect(o); unrelated(o) }
func disk(o Order) (int,error) {
 d,err:=prepare(o)
 if err!=nil {rollback(o);return -1,err}
 println("disk")
 save(d)
 return 10,nil
}
func network(o Order)(int,error){
 d,err:=prepare(o)
 if err!=nil {return -2,err}
 println("net")
 save(d)
 return 20,nil
}
func unrelated(o Order){
 _,err:=prepare(o)
 if err!=nil{return}
 save(Draft{o.ID+1})
}
`)

	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func exercise(){disk(Order{})}
func TestDisk(t *testing.T){exercise()}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, p := range report.Refactorings {
		if p.Kind == design.RepeatedWorkflow {
			if strings.Contains(p.Action, "other") {
				t.Fatalf("unrelated value joined the workflow: %s", p.Action)
			}

			if !hasSpan(p.Tests, "TestDisk") || !hasSpan(p.Tests, "exercise") {
				t.Fatalf("missing linked tests: %+v", p.Tests)
			}

			checkWorkflowOrder(
				t,
				p,
				[]string{"inspect", "prepare", workflowErrorStep, "save"},
				[]string{
					"disk",
					"network",
					"rollback",
					"println",
					"net",
					"10, nil",
					"20, nil",
					"return -1",
					"return -2",
				},
			)

			return
		}
	}

	t.Fatal("missed result passed between steps")
}

func TestWorkflowChoosesCompatibleExit(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(&lib.Task{})")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Task struct{ Flag bool; Counter,Reset,Discard,Extra,Failed int }
func Serve(t *Task){a(t);b(t)}
func begin(t *Task){println(t.Flag)}
func end(t *Task){println(t.Reset)}
func a(t *Task){begin(t);if left(t){end(t)}}
func b(t *Task){begin(t);if right(t){end(t)}}
func left(t *Task) bool {
 if t.Flag { t.Discard=0;t.Extra=0;t.Failed=0;return false }
 t.Counter++
 t.Reset=0
 return true
}
func right(t *Task) bool {
 if t.Flag { t.Discard=0;t.Extra=0;t.Failed=0;return false }
 t.Counter--
 t.Reset=0
 return true
}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, plan := range report.Refactorings {
		if plan.Kind != design.RepeatedWorkflow {
			continue
		}

		checkWorkflowOrder(
			t,
			plan,
			[]string{"begin", ".Counter", ".Reset", "end"},
			[]string{"+ 1", "- 1"},
		)

		if strings.Contains(strings.Join(plan.Steps, " "), ".Discard") {
			t.Fatalf("impossible exit: %+v", plan.Steps)
		}

		return
	}

	t.Fatal("lost the shorter compatible path")
}
