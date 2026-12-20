package lint

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

func TestSiblingImplementationsIncludeCorrespondingHelpers(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Group16(nil); lib.Group32(nil)")

	const code = `
type Range16 struct { Min, Max int16 }
func Group16(sets [][]int16) []Range16 {
 output := make([]Range16,0,len(sets))
 for i, batch := range sets {
  if len(batch)==0 {
   continue
  }
  bounds := bounds16[int16](batch)
  if bounds.Min == bounds.Max {
   continue
  }
  if i == 0 {
   log.Print(i)
  }
  output = append(output,bounds)
 }
 return output
}
func bounds16[T ~int16](batch []T) Range16 {
 low := int16(batch[0])
 high := low
 for _,raw:=range batch[1:] {
  item := int16(raw)
  if item<low {
   low=item
   log.Print(int16(low))
  }
  if item>high {
   high=item
   log.Print(int16(high))
  }
 }
 return Range16{low,high}
}
`

	variant := strings.NewReplacer("16", "32", "batch", "chunk", "low", "lowest").Replace(code)
	writeFile(
		t,
		filepath.Join(dir, "lib", "lib.go"),
		"package lib\nimport \"log\"\n//line alt.go:500\n"+code+variant,
	)

	report := new(observe.Report)
	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})

	var warnings []Issue

	for _, issue := range issues {
		if issue.Kind == smells.SiblingClone {
			warnings = append(warnings, issue)
		}
	}

	if len(warnings) != 1 || RuleSeverity(warnings[0].Kind) != SeverityWarning ||
		!strings.Contains(warnings[0].Message, "bounds32") {
		t.Fatalf("want one warning covering both helpers, got %s", joinMessages(issues))
	}

	if len(report.Consolidations) != 1 {
		t.Fatalf("expected a single consolidation, got %+v", report.Consolidations)
	}

	edit := report.Consolidations[0]
	if got, want := FormatIssuePosition(
		warnings[0],
	), edit.Groups[0].Siblings[0].Position; got != want {
		t.Fatalf("diagnostic at %s does not point to the section at %s", got, want)
	}

	if len(edit.Groups) != 2 || edit.NetLines <= 0 {
		t.Fatalf("expected a saving across two groups: %+v", edit)
	}

	checkMatchingLines(t, edit)
}

func checkMatchingLines(t *testing.T, edit observe.Consolidation) {
	t.Helper()

	if edit.Impact != nil || edit.AddedLines == 0 ||
		edit.NetLines != edit.MatchedLines-edit.AddedLines {
		t.Fatalf(
			"estimate must charge for the shared code and leave the call graph intact: %+v",
			edit,
		)
	}

	count := 0

	for _, group := range edit.Groups {
		if !strings.Contains(group.Reference.Position, "lib.go:") {
			t.Fatalf("expected physical file location: %+v", group)
		}

		previous := 0
		for _, run := range group.Runs {
			if run.Reference <= previous || run.Lines <= 0 ||
				len(run.Siblings) != len(group.Siblings) {
				t.Fatalf("invalid matching ranges: %+v", group)
			}

			previous = run.Reference + run.Lines - 1
			count += run.Lines * len(run.Siblings)
		}
	}

	if count != edit.MatchedLines {
		t.Fatalf("runs account for %d lines, estimate credits %d", count, edit.MatchedLines)
	}
}

func TestSiblingExcludesCallsAlreadyShared(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	// A single long call is not a repeated implementation.
	first := "func Format16(x int16) string {\nreturn fmt.Sprint(\n" + strings.Repeat(
		"x,\n",
		24,
	) + ")\n}\n"
	second := strings.ReplaceAll(first, "16", "32")
	writeFile(t, filepath.Join(dir, "sample.go"), "package sample\nimport \"fmt\"\n"+first+second)

	for _, issue := range lintInDir(t, dir) {
		if issue.Kind == smells.SiblingClone {
			t.Errorf("incidental overlap: %s", issue.Message)
		}
	}
}

func TestSiblingExtractablePrefix(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)

	const part = `
  total := first ^ second
  total += bits.Reverse16(second)
  total >>= 2
  total -= bits.RotateLeft16(first, 9)
  total ^= first
  total += second
  total *= first
  total += bits.ReverseBytes16(total)
  total >>= 1
  total |= second
  total ^= bits.Reverse16(first)
  defer println(total)
`
	writeFile(t, filepath.Join(dir, "lib.go"), `package sample
import "math/bits"
//line virtual.go:500
func firstPair(first,second uint16) uint16 {
 if first==0{return second}
`+part+`
 return 1+total
}
func nextPair(first,second uint32) int {
 first+=second
`+strings.ReplaceAll(part, "16", "32")+`
 return int(total)
}
`)

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	if len(report.Consolidations) != 1 {
		t.Fatalf("expected one section, got %+v", report.Consolidations)
	}

	c := report.Consolidations[0]
	if !c.Groups[0].Section || c.MatchedLines != 11 || c.AddedLines < 5 ||
		c.NetLines != c.MatchedLines-c.AddedLines {
		t.Fatalf("exclude defer and charge for returning total: %+v", c)
	}

	checkMatchingLines(t, c)
}
