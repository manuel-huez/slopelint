package lint

import (
	"fmt"
	"go/scanner"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	ignoreMarker      = "slopelint:ignore"
	staleIgnoreKind   = "stale_ignore"
	invalidIgnoreKind = "invalid_ignore"
	ownerFileRule     = "oversized_owner_file"
	parseErrorKind    = "parse_error"
)

// IgnoreHint tells agents when they may add an ignore. It is printed once
// after findings, not in each message.
const IgnoreHint = "slopelint: fix errors in the code. Warnings are optional. First check what each part is for, who owns and calls it, and delete, merge or simplify what does not need to exist. Only when no clean change improves the code, show the user your plan and why it fails, and ask. Add `//slopelint:ignore <rule> -- <reason>` (`#` in Python) on the line above the reported line only after the user approves. Code review findings cannot be ignored."

// ignoreDirective is one `slopelint:ignore <rule> -- <reason>` comment. It
// covers the first code line after it, or its own line when it trails code;
// a file-level rule is covered anywhere in the file.
type ignoreDirective struct {
	file   string
	line   int
	target int
	rule   string
	used   bool
}

// ignoreSet holds the directives of the scanned files. complete is true when
// the scan covers every file a finding could come from, so an unused
// directive is stale rather than out of scope.
type ignoreSet struct {
	byTarget map[ignoreKey]*ignoreDirective
	byFile   map[ignoreKey]*ignoreDirective
	all      []*ignoreDirective
	invalid  []Issue
	complete bool
}

type ignoreKey struct {
	file string
	line int
	rule string
}

// loadIgnores reads the directives of files. Unreadable files are skipped:
// lint reports their load errors.
func loadIgnores(files []string) *ignoreSet {
	set := &ignoreSet{
		byTarget: make(map[ignoreKey]*ignoreDirective),
		byFile:   make(map[ignoreKey]*ignoreDirective),
	}

	seen := make(map[string]bool, len(files))

	for _, file := range files {
		file = filepath.Clean(file)
		if seen[file] {
			continue
		}

		seen[file] = true

		if data, err := os.ReadFile(file); err == nil {
			set.parse(file, data)
		}
	}

	return set
}

func (set *ignoreSet) markComplete() {
	set.complete = true
}

// sourceComment is a comment that opens with the ignore marker. trailing
// means code precedes it on its line.
type sourceComment struct {
	line     int
	text     string
	trailing bool
}

// parse adds the directives of one file. Each covers the next line holding
// code, so doc comments and decorators may sit between it and the code.
func (set *ignoreSet) parse(file string, data []byte) {
	var (
		comments  []sourceComment
		codeLines []int
	)

	if filepath.Ext(file) == ".go" {
		comments, codeLines = goIgnoreComments(data)
	} else {
		comments, codeLines = scriptIgnoreComments(file, data)
	}

	for _, comment := range comments {
		dir := set.directive(file, comment.line, comment.text)
		if dir == nil {
			continue
		}

		// With no code after it, a directive covers its own line, so it is
		// reported stale instead of being dropped.
		dir.target = comment.line
		if next, _ := slices.BinarySearch(codeLines, comment.line+1); !comment.trailing &&
			next < len(codeLines) {
			dir.target = codeLines[next]
		}

		set.add(dir)
	}
}

// goIgnoreComments tokenizes Go source, so markers inside string literals,
// such as test fixtures, are not directives.
func goIgnoreComments(data []byte) ([]sourceComment, []int) {
	var (
		comments  []sourceComment
		codeLines []int
		scan      scanner.Scanner
	)

	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(data))
	scan.Init(file, data, nil, scanner.ScanComments)

	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			return comments, codeLines
		}

		line := file.PositionFor(pos, false).Line

		switch {
		case tok == token.COMMENT:
			text := strings.TrimSpace(strings.TrimPrefix(lit, "//"))
			if strings.HasPrefix(text, ignoreMarker) {
				comments = append(comments, sourceComment{
					line:     line,
					text:     text,
					trailing: slices.Contains(codeLines, line),
				})
			}
		case tok == token.SEMICOLON && lit == "\n":
		case len(codeLines) == 0 || codeLines[len(codeLines)-1] != line:
			codeLines = append(codeLines, line)
		}
	}
}

// scriptIgnoreComments scans TypeScript and Python by line. Decorators and
// comment lines do not count as code.
func scriptIgnoreComments(file string, data []byte) ([]sourceComment, []int) {
	marker := "//"
	if filepath.Ext(file) == ".py" {
		marker = "#"
	}

	var (
		comments  []sourceComment
		codeLines []int
	)

	for index, raw := range strings.Split(string(data), "\n") {
		text := strings.TrimSpace(raw)

		if at := strings.Index(text, ignoreMarker); at >= 0 {
			code, opens := strings.CutSuffix(strings.TrimRight(text[:at], " \t"), marker)
			if opens {
				comments = append(comments, sourceComment{
					line:     index + 1,
					text:     text[at:],
					trailing: code != "",
				})
			}
		}

		if text != "" && !strings.HasPrefix(text, marker) && !strings.HasPrefix(text, "@") &&
			(marker != "//" || !strings.HasPrefix(text, "/*") && !strings.HasPrefix(text, "*")) {
			codeLines = append(codeLines, index+1)
		}
	}

	return comments, codeLines
}

// directive parses one marker comment; a malformed one becomes an
// invalid_ignore issue.
func (set *ignoreSet) directive(file string, line int, comment string) *ignoreDirective {
	rest := strings.TrimSpace(strings.TrimPrefix(comment, ignoreMarker))
	rule, reason, _ := strings.Cut(rest, "--")
	rule = strings.TrimSpace(rule)

	report := func(message string) *ignoreDirective {
		set.invalid = append(set.invalid, Issue{
			Kind:     invalidIgnoreKind,
			Message:  message,
			position: ignorePosition(file, line),
		})

		return nil
	}

	switch {
	case rule == "" || strings.ContainsAny(rule, " \t"):
		return report("slopelint:ignore needs one rule name, then `-- <reason>`")
	case strings.TrimSpace(reason) == "":
		return report(
			fmt.Sprintf(
				"slopelint:ignore %s needs `-- <reason>`: why no clean change improves the code, as the user approved",
				rule,
			),
		)
	case !ignorableRule(rule):
		return report(rule + " cannot be ignored; change the code")
	}

	return &ignoreDirective{file: file, line: line, rule: rule}
}

func (set *ignoreSet) add(dir *ignoreDirective) {
	set.all = append(set.all, dir)
	set.byTarget[ignoreKey{file: dir.file, line: dir.target, rule: dir.rule}] = dir

	if dir.rule == ownerFileRule || dir.rule == wideDirectoryRule {
		set.byFile[ignoreKey{file: dir.file, rule: dir.rule}] = dir
	}
}

// ignorableRule rejects code review findings, which must be fixed, and the
// rules that police ignores themselves.
func ignorableRule(rule string) bool {
	switch rule {
	case staleIgnoreKind, invalidIgnoreKind, parseErrorKind:
		return false
	}

	return !slices.Contains(slices.Collect(maps.Values(codeReviewFindingKinds)), rule)
}

// filter drops the issues a directive covers and marks those directives used.
func (set *ignoreSet) filter(issues []Issue) []Issue {
	if set == nil || len(set.all) == 0 {
		return issues
	}

	kept := issues[:0:0]

	for _, issue := range issues {
		position := issuePosition(issue)
		file := filepath.Clean(position.Filename)

		dir := set.byTarget[ignoreKey{file: file, line: position.Line, rule: issue.Kind}]
		if dir == nil {
			dir = set.byFile[ignoreKey{file: file, rule: issue.Kind}]
		}

		if dir == nil {
			kept = append(kept, issue)
			continue
		}

		dir.used = true
	}

	return kept
}

// stale returns, on a complete scan, the directives for rules that covers
// accepts that no finding used. Duplicate findings are checked apart from the
// rest, so each side asks for its own rules.
func (set *ignoreSet) stale(covers func(rule string) bool) []Issue {
	if set == nil || !set.complete {
		return nil
	}

	var issues []Issue

	for _, dir := range set.all {
		if !covers(dir.rule) || dir.used {
			continue
		}

		where := fmt.Sprintf("at line %d", dir.target)
		if dir.rule == ownerFileRule || dir.rule == wideDirectoryRule {
			where = "in this file"
		}

		issues = append(issues, Issue{
			Kind: staleIgnoreKind,
			Message: fmt.Sprintf(
				"nothing reports %s %s anymore",
				dir.rule,
				where,
			),
			position: ignorePosition(dir.file, dir.line),
		})
	}

	return issues
}

func ignorePosition(file string, line int) token.Position {
	return token.Position{Filename: file, Line: line, Column: 1}
}

// ruleGuide says what a rule finds and how to fix its findings. Output shows
// it once above the findings of that rule, so each finding message carries
// only what differs between findings.
type ruleGuide struct {
	finds string
	fix   string
}

const (
	sizeFixFirst = "First check what each part is for and who calls it, and delete what nothing needs: legacy paths, code only tests use, redundant checks, defensive code for cases that cannot happen. "
	reviewFix    = "Apply the advice on each line. Code review findings cannot be ignored."
	groupingFix  = "Split related declarations into groups with blank lines or group comments."
	redundantFix = "Delete the redundant code; the evidence shows the paths that already decide it."
	staleFix     = "Delete the directive."
	resultFix    = "Return ordinary results: a value and an error, or a named struct."
)

var ruleGuides = map[string]ruleGuide{
	"abstraction_overkill": {
		"Private interfaces with one implementation",
		"Use the concrete type unless code really swaps implementations.",
	},
	apiOverkillKind: {
		"APIs more flexible than their callers need",
		"Pass config or values directly, and remove parameters every caller sets the same way.",
	},
	"append_ceremony": {
		"Guards around append that append already handles",
		"Delete the guard.",
	},
	"behavior_clone": {
		"Functions or blocks with the same behavior",
		"Merge the copies into one function that every copy calls, taking the values each copy reads as parameters.",
	},
	"sibling_clone": {
		"Similar Go implementations that could share code",
		"Compare the differences and side effects. Share the common steps only if the result is simpler.",
	},
	"narrow_state": {
		"Interface data that callers have to unpack repeatedly",
		"Consider a typed argument or distinct task variants. Preserve nil and invalid input handling.",
	},
	"pass_through_record": {
		"Intermediate records that forward fields between representations",
		"Map the input directly to its consumers if the intermediate record owns no other behavior.",
	},
	"repeated_workflow": {
		"Shared work across Go functions, helpers and callbacks",
		"Compare the inputs, effects, failure paths and sharing costs. Keep distinct behavior and cleanup order intact.",
	},
	"specialize_layer": {
		"Helpers whose callers select simpler implementations",
		"Compare each caller's fixed choices and the cost of the surviving paths before removing the layer.",
	},
	"bool_mode_param": {
		"Private functions switched by a literal bool",
		"Split into named functions, or use a typed mode.",
	},
	"boolean_ceremony": {
		"Ifs that only produce true or false",
		"Use the boolean expression the finding shows.",
	},
	"comment_crutch": {"Comments that explain unclear code", reviewFix},
	"comment_excuse": {
		"Comments and suppressions that excuse code instead of fixing it",
		reviewFix,
	},
	"comment_noise": {
		"Comments that restate the code",
		"Delete the comment, or rename so the code says it. " + reviewFix,
	},
	"complexity_simplification": {
		"Functions with branches or guards that can go",
		"Remove the redundant branches and guards before adding control flow.",
	},
	"const_grouping": {"Long const blocks", groupingFix},
	"const_value_test": {
		"Tests that only check constants",
		"Delete the test, or test behavior that uses the value.",
	},
	"control_flow_merge": {
		"Branches, cases, and guards that repeat a neighbor",
		"Merge them: join the conditions or case lists, hoist a body both if and else share, and delete guards that repeat the next return.",
	},
	"control_flow_pyramid": {
		"Nested ifs at the end of a function",
		"Turn the conditions into early returns at the top.",
	},
	"detached_context": {
		"New root contexts where a caller's context is available",
		"Derive from the context the function or its caller has, such as ctx, cmd.Context() or r.Context(); start root contexts only in main.",
	},
	"dead_code": {
		"Declarations nothing reachable uses, fields no code sets, and fields production code never reads",
		"Delete them, with the code and tests that only exist for them. A field never set is always its zero value: also delete the branches that test it. For a field never read, delete its assignments but keep any side effects of the values assigned.",
	},
	"field_leak": {
		"Code in two or more functions outside a guarded struct changing the same field, or reading into it while it changes",
		"Move the field operations onto methods of the owning struct so callers use a narrow interface.",
	},
	"generic_naming": {
		"Private helpers with generic names",
		"Rename the helper for what it does, or inline it.",
	},
	"god_receiver": {
		"Types with over 40 methods, counting functions that take *T first, after any context, and methods of types they embed or extend, unless other types share them",
		sizeFixFirst + "Then simplify methods more complex than their job, merge methods that differ without need, move methods another type owns, and split the rest by responsibility so each new type owns its own state. Moving methods into an embedded type, or into functions that take the type, is not a fix.",
	},
	"guard_complexity": {
		"Input guards mixed with other work",
		"Keep the validation guards together at the top, or split the function.",
	},
	"helper_fragment": {
		"Private helpers that are a piece of their only caller",
		reviewFix,
	},
	"invalid_contract": {
		"Malformed slopelint:ensures directives",
		"Write `<param>[.<field>...] ==|!= <nil|true|false|\"string\"|int>`.",
	},
	"invalid_ignore": {
		"Malformed slopelint:ignore directives",
		"Write `//slopelint:ignore <rule> -- <reason>` for a rule that is not a code review rule.",
	},
	"local_field": {
		"Fields only one function uses, which sets them before every read",
		"Make the field a local variable of that function.",
	},
	"long_function": {
		"Functions over 40 statements; closures inside count, but one called from two places or passed as a Python callback counts as its own function; a switch counts one per case plus its longest case, and an error check that only returns counts as one",
		sizeFixFirst + "Then give each separate job its own function, starting with the largest statements. Cutting a function into steps that each have one caller only moves the code.",
	},
	"long_param_list": {
		"Functions with over 6 parameters, not counting Python parameters with defaults",
		sizeFixFirst + "Then group related parameters into a struct, or split the function.",
	},
	"long_result_list": {
		"Functions with over 3 results, not counting a trailing error",
		sizeFixFirst + "Then return a named struct.",
	},
	"loop_external_call": {
		"Network or database calls inside loops",
		"Batch the requests, or move them out of the loop.",
	},
	"loop_invariant_work": {
		"Work inside loops that does not depend on the loop",
		"Move the work out of the loop, or build the lookup once before it.",
	},
	"loop_membership_scan": {
		"Membership scans inside loops",
		"Build a set before the loop.",
	},
	"loop_sort": {
		"Sorts inside loops",
		"Sort once outside the loop, or keep the order as you insert.",
	},
	"mixed_const_prefixes": {"Const blocks that mix unrelated families", groupingFix},
	"module_cycle": {
		"TypeScript or Python modules that import each other in a cycle",
		"Break the cycle by extracting shared types or moving the lower-level dependency to its own module.",
	},
	"nested_lookup_loop": {
		"Nested loops that look items up",
		"Build a lookup map before the outer loop.",
	},
	"normalization_ceremony": {
		"Normalization computed more than once",
		"Bind the normalized value once.",
	},
	"optional_result_triple": {"Functions that return (value, ok, error)", resultFix},
	"oversized_owner_file": {
		"Files over 1,000 lines",
		sizeFixFirst + "Then split the rest by responsibility so the whole file can be reviewed.",
	},
	"pairwise_comparison_loop": {
		"Nested loops that compare every pair",
		"Sort with two pointers, sweep, or bucket the inputs.",
	},
	parseErrorKind: {
		"Files the parser cannot read",
		"Other rules skip these files. If the code is valid, the tree-sitter grammar has a bug.",
	},
	"parametric_clone": {
		"Functions or blocks that differ only in one or two values, fields, or callees",
		"Keep one function, call it from each copy, and pass the differing values as parameters.",
	},
	"predicate_signature": {
		"Is-functions that do not return bool",
		"Change the signature as the finding says.",
	},
	"prod_must_panic": {
		"Production code that panics on an error",
		"Return the error, or prove the invariant before the call.",
	},
	"range_ceremony": {
		"Guards around range that range already handles",
		"Delete the guard.",
	},
	redundantConditionKind: {
		"Conditions decided by earlier checks, all callers or all possible queue inputs",
		redundantFix,
	},
	"redundant_default": {
		"Default cases that cannot run",
		"Remove the fallback. If the switch must return, handle the last possible case after the switch. Keep any required type binding.",
	},
	"redundant_guard": {
		"Guards that cannot change a return value or the final value of a local copy",
		"Keep the later return, remove the no-op assignment, or make the assignment unconditional as indicated.",
	},
	"redundant_subexpression": {
		"Boolean operands that are already decided or cannot affect the result",
		"Simplify the indicated operand. Preserve other tests and their side effects.",
	},
	"repeated_test_fixture": {
		"Test fixtures copied between tests",
		"Build the fixture once in the test builder that owns it.",
	},
	"result_wrapper": {
		"Private structs that only wrap a value and a status",
		resultFix,
	},
	"semantic_duplicate": {
		"Functions with similar source or behavior",
		"Merge them into one implementation. A match is a hint, not proof: if the two do different jobs, they can stay.",
	},
	"sentinel_error_break": {
		"Sentinel errors used to stop a callback",
		"Use an explicit stop signal.",
	},
	"serialization_ceremony": {
		"Encoding methods the standard library already covers",
		"Delete the method the finding names.",
	},
	"stale_complexity_suppression": {"Complexity //nolint on code without decisions", staleFix},
	"stale_ignore":                 {"slopelint:ignore directives that no finding uses", staleFix},
	"swallowed_error":              {"Dropped or caught errors that hide failures", reviewFix},
	"table_test_grouping": {
		"Table tests without case names",
		"Name each case so failures say which scenario broke.",
	},
	"temp_alias": {
		"Locals that only rename an expression for one use",
		"Inline the expression.",
	},
	"test_fatal_panic": {
		"Panics after a test's fatal call",
		"Return the zero value instead.",
	},
	"test_focused": {
		"Focused tests that skip the rest of the file",
		"Remove .only, fit, or fdescribe.",
	},
	"test_global_func_stub": {
		"Tests that reassign package function variables",
		"Pass the dependency through the API that owns it.",
	},
	"test_mock_only": {"Tests that only check mocks", reviewFix},
	"test_no_assertion": {
		"Tests that cannot fail",
		"Delete the test, or make it check behavior that can fail.",
	},
	"test_not_parallel": {
		"Tests that run serially or call t.Parallel() twice",
		"Do what the finding says. A serial test needs `//slopelint:serial <reason>` that names the shared state.",
	},
	"duplicate_test_case": {
		"Go test cases with the same deterministic calls, inputs and failure checks",
		"Keep one case or check a distinct outcome. A different label or diagnostic alone does not change the check.",
	},
	"ineffective_assertion": {
		"A Go test condition cannot trigger its failure call",
		"Check the intended result or remove the redundant assertion. Preserve required setup and effects.",
	},
	"masked_test_case": {
		"A Go test accepts any error and its inputs prevent a later check",
		"Supply valid earlier inputs and check the intended error. Keep the case if the earlier rejection is the contract.",
	},
	untestedBranchKind: {
		"A branch that the inputs from the analyzed Go tests rule out",
		"Add a test that requires the missing behavior or remove the unsupported branch. Keep any necessary effects.",
	},
	unassertedBranchKind: {
		"A branch whose result can change without affecting any analyzed Go test outcome",
		"Add a test that fails for the reported change or simplify the branch if unsupported. Preserve effects of the condition.",
	},
	redundantBranchKind: {
		"A branch whose choice has no effect on any analyzed production or test caller",
		"Keep the reported alternative and preserve any effects of evaluating the condition.",
	},
	"untested_path": {
		"A production path with no in-process route from the analyzed Go tests",
		"Add a test that requires the behavior or remove the unsupported path. Check for external tests before deleting code.",
	},
	"unused_result": {
		"Go results discarded by all callers, including through intermediate calculations",
		"Remove the unused result and adjust callers. Preserve required effects, error handling and deferred work.",
	},
	constantResultKind: {
		"A Go result that always has the same value on normal return",
		"Remove that result and simplify its callers. Keep the call, its effects and any other results.",
	},
	"unasserted_result": {
		"A return value discarded by production only feeds diagnostics or discarded computations in tests",
		"Remove the unused value or check the behavior it represents in a test. Preserve the call's effects.",
	},
	"test_only_result": {
		"A test reads a result that production callers discard",
		"Check why the test needs the result and whether the production API should expose it.",
	},
	"unassigned_input": {
		"Production reads a field with no direct nonzero production assignment or direct test use",
		"Remove the unsupported input or add a test that exercises it and checks the outcome. Check for indirect writes before deleting code.",
	},
	"test_only_guard": {
		"A test selects a different path or rejects a simplification that preserves production behavior",
		"Keep the branch if the tested input is supported. Otherwise review the branch and its test together.",
	},
	"test_only_parameter": {
		"Production calls pass one fixed argument and a test supplies a different value",
		"Check whether production needs the option. Remove the parameter and adjust affected tests if it does not.",
	},
	"test_only_input": {
		"Production reads a field that only test code appears to populate directly",
		"Check whether the field is an intentional test hook or a supported input before changing it.",
	},
	"test_repeated_steps": {"Tests that should share a table or fixture", reviewFix},
	"test_serial_excuse":  {"Weak //slopelint:serial reasons", reviewFix},
	"test_sleep": {
		"Real sleeps in tests",
		"Wait on the event, channel, or condition, or use a fake clock or timers.",
	},
	"test_support_filename": {
		"Shared test-only files without the test_support marker",
		"Rename the file to include test_support, such as helpers_test_support.go, and keep the .go suffix.",
	},
	"test_trivial":  {"Tests that check nothing real", reviewFix},
	"test_wasteful": {"Tests that waste time", reviewFix},
	"trivial_wrapper": {
		"Helpers that only forward",
		"Inline it at the caller, or merge the names.",
	},
	"type_grouping": {"Long type blocks", groupingFix},
	"type_tangle": {
		"Over 7 package types mutually referencing each other in a cycle",
		"Separate responsibilities into clear layers so types depend in one direction.",
	},
	"unreachable_case": {"Switch cases that cannot run", redundantFix},
	"unreachable_range": {
		"Loops over slices that are always empty",
		"Remove the loop. Check the slice's other uses separately.",
	},
	"unused_private_param": {
		"Private functions with unused parameters",
		"Remove the parameter and update callers." + " Name it _ if the signature must keep it.",
	},
	"var_grouping": {"Long var blocks", groupingFix},
	"wide_directory": {
		"Directories with over 25 production source files",
		"Group related files into cohesive subpackages or subdirectories by responsibility.",
	},
}

// RuleGuide returns what a rule finds and how to fix it; both are empty for
// an unknown rule.
func RuleGuide(kind string) (string, string) {
	guide := ruleGuides[kind]

	return guide.finds, guide.fix
}
