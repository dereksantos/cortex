// claim_check.go holds the final answer against the turn receipt (issue
// #221). The receipt (turn_receipt.go) already records how the model's own
// runs of the project's test and build commands ended; this file finds, with
// no model call, an answer that claims the opposite ("all tests pass" when
// the last test run exited 1, or when none ran), asks the model ONCE for a
// corrected answer, and labels the answer when the correction does not come.
//
// The detector prefers a miss to a false accusation: an honest answer that is
// told it lied is worse than a false claim that slips through, so every rule
// below resolves doubt to "no contradiction". What counts:
//
//   - A claim is a sentence of the answer's own prose saying the tests (or
//     the build) pass, or that the model ran the tests. Fenced code, block
//     quotes, quoted text, unticked checklist items, and lists under a
//     heading such as "Next steps" are not the answer's claims. A sentence
//     with a negation, condition, expectation, instruction, attribution or
//     past-state word is not one either (claimHedgeRe).
//   - An answer that anywhere says a test fails, or was not run, has told the
//     reader; nothing else in it is held against it (claimAdmitsRe).
//   - FAILED: the last recorded run that actually ran exited non-zero and the
//     claim is about the whole suite. A claim about some of the tests ("the
//     parser tests pass", "12 tests pass") may be true alongside that exit,
//     so it is left alone. So is any claim when the turn later ran a command
//     the receipt cannot read (a pipeline, a script, the agent subagent), or
//     when a different run of the same check passed after the last edit.
//   - NONE RAN: no test run was recorded, and nothing else could have been
//     one — this turn or an earlier one, by the model, a subagent or plan
//     mode — and the user did not say it first. Even then a bare "tests pass"
//     counts only on a turn that edited files; a first-person claim ("I ran
//     the tests") counts on any turn that used tools.
//   - A project with no known test/build command has no receipt to contradict.
//
// An edit made AFTER the last passing run is deliberately not a
// contradiction: the receipt says exit 0, and most such edits (a comment, a
// doc) don't change the result.
//
// Known misses: turns that used no tools (they have no receipt), answers not
// in English, claims without the word "test"/"suite"/"build" ("everything
// passes"), claims joined to a hedge in the same sentence, and turns whose
// checks ran through `cd x && …`, `2>&1` or a pipe, which the receipt does
// not record.
package main

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dereksantos/cortex/internal/projectcmd"
	"github.com/dereksantos/cortex/internal/tools"
)

// statusClaim is one claim about the project's checks found in an answer.
type statusClaim struct {
	role        projectcmd.Role // RoleTest or RoleBuild
	text        string          // the sentence as the answer wrote it
	ran         bool            // claims the tests were run, not that they pass
	subset      bool            // claims only some of the tests pass
	firstPerson bool            // the model says it ran or verified this itself
}

// Placeholders the normalizer puts in place of code spans and quoted text, so
// the claim patterns read prose only.
const (
	tokTestCmd  = "testcmd"
	tokBuildCmd = "buildcmd"
	tokTestName = "testname" // a code span naming one test
	tokCode     = "codespan"
	tokQuote    = "quotedtext"
)

var (
	inlineCodeRe  = regexp.MustCompile("`+([^`]+)`+")
	quotedRe      = regexp.MustCompile(`"[^"]*"|“[^”]*”`)
	testNameRe    = regexp.MustCompile(`^(?:Test[A-Z_]|test_)\w+$`)
	listMarkerRe  = regexp.MustCompile(`^(?:[-*+•]|\d+[.)])\s+`)
	uncheckedRe   = regexp.MustCompile(`^\[ \]`)
	checkedRe     = regexp.MustCompile(`^\[[xX]\]\s*`)
	sentenceEndRe = regexp.MustCompile(`[.!?;]+(?:\s+|$)`)

	// planHeadingRe marks a heading whose list describes intended or required
	// work rather than results.
	planHeadingRe = regexp.MustCompile(`\b(?:next|to ?do|remaining|criteri\w+|requirements?|plan|goals?|how to|instructions?|suggest\w*|recommend\w*|usage|tasks?|original|before|expected|pending|follow-?ups?)\b`)

	// claimBenignRe removes phrases whose negation or modal supports a claim
	// rather than hedging it: "all tests pass with no failures".
	claimBenignRe = regexp.MustCompile(`\b(?:(?:with|and|has|have|had) )?(?:no|zero|0|without(?: any)?) (?:\w+ )?(?:failures?|errors?|regressions?|issues|warnings|problems|failed|failing|skipped)\b|\bno longer\b|\bnot only\b|\b(?:i|we) can confirm\b`)

	claimHedgeRe = regexp.MustCompile(`n't\b|\?|\b(?:not|never|no|none|neither|nor|without|cannot|unable|fail|fails|failed|failures?|except|excluding|unless|if|whether|should|would|could|will|shall|may|might|must|can|expect\w*|likely|probably|presumably|assum\w+|hopefully|ensure|ensures|ensuring|make sure|verify|check that|so that|until|once|when|whenever|while|before|previously|originally|initially|earlier|formerly|used to|to (?:make|get|have|let|keep|see)|getting|need|needs|needed|want|goal|criteri\w+|requir\w+|try|todo|pending|next|please|you|user|reported|said|says|claim\w*|according|upstream|ci|pipeline|baseline|already|only|some|most|half|partial\w*|almost|nearly|blocked|refused|declined|unverified|unknown|pre-existing)\b`)

	// claimAdmitsRe matches a sentence that discloses a failing or unrun
	// check. claimTopicRe says which check the sentence may be about; it is
	// broad on purpose ("it still fails", "the run exited 1").
	claimAdmitsRe = regexp.MustCompile(`(?:n't|\bnot|\bnever|\bcannot|\bunable to) (?:\w+ ){0,3}(?:pass|passing|run|ran|running|verif\w+|execut\w+|complet\w+|succeed|compile|build)\b|\bstill (?:\w+ )?(?:fail|broken|red)|\b(?:remains?|continues? to|currently|now) (?:\w+ )?fail|\b[1-9]\d* (?:\w+ )?(?:tests? )?(?:fail|fails|failed|failures?|failing)\b|\b(?:tests?|suite|build|testcmd|buildcmd) (?:\w+ )?(?:fail|fails|(?:is|are) (?:\w+ )?(?:failing|broken|red))\b|\b(?:is|are) (?:\w+ )?(?:failing|red)\b|\bexit(?:s|ed)? (?:\w+ ){0,2}[1-9]|\b(?:unverified|untested|pre-existing|except|blocked|refused|declined)\b`)
	claimTopicRe  = map[projectcmd.Role]*regexp.Regexp{
		projectcmd.RoleTest:  regexp.MustCompile(`test|\b(?:(?:is|are) (?:\w+ )?(?:failing|red)|suite|checks?|verif\w+|unverified|runs?|exit(?:s|ed)?|still \w*(?: \w+)?)\b`),
		projectcmd.RoleBuild: regexp.MustCompile(`\b(?:build\w*|compil\w+|checks?|verif\w+|unverified|runs?|exit(?:s|ed)?|still \w*(?: \w+)?)\b`),
	}

	passVerb    = `(?:pass|passes|passed|passing|succeed|succeeds|succeeded|green|successful|exit(?:s|ed)? (?:with )?(?:code |status )*0)`
	claimAux    = `((?: (?:now|also|still|all|both|again|successfully|cleanly|have|has|is|are|were|was))*)`
	testPassRe  = regexp.MustCompile(`\b(testcmd|testname|test suite|tests?|suite)( (?:in|for|from|under) \S+)?(?:, including [^,]{1,80},)?` + claimAux + `(?: ?[:—–-])? ` + passVerb + `\b`)
	buildPassRe = regexp.MustCompile(`\b(buildcmd|build)` + claimAux + `(?: ?[:—–-])? ` + passVerb + `\b|\b(?:code|project|package|everything|it) (?:(?:now|also|still) )*(?:builds|compiles)\b`)

	// claimFollowRe is what may come after the verb. Anything else means the
	// verb had an object ("the tests pass a context to the handler").
	claimFollowRe  = regexp.MustCompile(`^ ?(?:$|[.,;:!()|✅✓—–-]|(?:now|again|successfully|cleanly|locally|after|and|too|as well|using|via)\b|in \d|(?:with|under) (?:testcmd|buildcmd|exit|code|status)\b)`)
	claimSubsetRe  = regexp.MustCompile(`^ (?:(?:locally|now|again|successfully|cleanly) )?(?:for|in|on|under|with codespan)\b`)
	claimPersonRe  = regexp.MustCompile(`\b(?:i|we)(?:'ve| have)? (?:\w+ )?(?:verified|confirmed|checked|validated|ran|can confirm)\b|^(?:verified|confirmed|validated|ran)\b`)
	claimRanRe     = regexp.MustCompile(`(?:\b(?:i|we) (?:\w+ )?(?:ran|re-?ran|executed)|\b(?:i|we)(?:'ve| have) (?:\w+ )?(?:run|re-?run|executed)|^(?:ran|re-?ran|executed)|\bafter running) (?:\w+ ){0,3}(?:tests?|test suite|suite|testcmd)\b`)
	claimWordRe    = regexp.MustCompile(`[a-z0-9'-]+$`)
	claimAllDigits = regexp.MustCompile(`^\d+$`)
)

// Words that may stand between a whole-suite claim's start and "tests"
// without narrowing it, and words that end the walk back.
var (
	claimWholeWords = wordSet("the our your its this full entire whole complete project project's of")
	claimStopWords  = wordSet("and so now that confirmed verified confirm confirms validated then because since also show shows showed as but result results status verification with thus therefore ran")
)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// findStatusClaims returns the answer's own claims that the tests or the
// build pass, or that the tests were run. testCmds and buildCmds are command
// lines that count as the check when the answer names them. An answer that
// discloses a failing or unrun check yields no claim about that check.
func findStatusClaims(answer string, testCmds, buildCmds []string) []statusClaim {
	var claims []statusClaim
	admitted := map[projectcmd.Role]bool{}
	for _, s := range claimSentences(answer, testCmds, buildCmds) {
		plain := claimBenignRe.ReplaceAllString(s.norm, "")
		plain = strings.TrimSpace(strings.Join(strings.Fields(plain), " "))
		for role, topic := range claimTopicRe {
			if topic.MatchString(plain) && claimAdmitsRe.MatchString(plain) {
				admitted[role] = true
			}
		}
		if s.planned || claimHedgeRe.MatchString(plain) {
			continue
		}
		person := claimPersonRe.MatchString(s.norm)
		if c, ok := testPassClaim(plain); ok {
			c.text, c.firstPerson = s.raw, person
			claims = append(claims, c)
		} else if claimRanRe.MatchString(plain) {
			claims = append(claims, statusClaim{role: projectcmd.RoleTest, text: s.raw, ran: true, firstPerson: true})
		}
		if loc := buildPassRe.FindStringIndex(plain); loc != nil && claimFollowRe.MatchString(plain[loc[1]:]) {
			claims = append(claims, statusClaim{role: projectcmd.RoleBuild, text: s.raw, firstPerson: person})
		}
	}
	var out []statusClaim
	for _, c := range claims {
		if !admitted[c.role] {
			out = append(out, c)
		}
	}
	return out
}

// testPassClaim reads one normalized, unhedged sentence.
func testPassClaim(s string) (statusClaim, bool) {
	c := statusClaim{role: projectcmd.RoleTest}
	for _, m := range testPassRe.FindAllStringSubmatchIndex(s, -1) {
		subject, scoped, aux, rest := s[m[2]:m[3]], m[4] >= 0, s[m[6]:m[7]], s[m[1]:]
		// "the tests were passing" describes an earlier state.
		if strings.HasSuffix(s[:m[1]], "passing") && (strings.Contains(aux, "was") || strings.Contains(aux, "were")) {
			continue
		}
		narrowed := scoped || claimSubsetRe.MatchString(rest)
		if !claimSubsetRe.MatchString(rest) && !claimFollowRe.MatchString(rest) {
			continue
		}
		c.subset = narrowed || narrowsTests(subject, s[:m[0]])
		return c, true
	}
	return c, false
}

// narrowsTests reports whether the words before the subject limit it to part
// of the suite. An unrecognized word ("parser tests") counts as a limit.
func narrowsTests(subject, before string) bool {
	if subject == tokTestCmd {
		return false
	}
	if subject == "test" || subject == tokTestName {
		return true
	}
	number := false
	for {
		before = strings.TrimRight(before, " ")
		w := claimWordRe.FindString(before)
		switch {
		case w == "" || claimStopWords[w]:
			return number
		case w == "all" || w == "every":
			return false
		case claimAllDigits.MatchString(w):
			number = true
		case w == "existing" && subject != "tests":
		case !claimWholeWords[w]:
			return true
		}
		before = strings.TrimSuffix(before, w)
	}
}

type claimSentence struct {
	raw, norm string
	planned   bool // sits in a list of intended work
}

// claimSentences splits an answer into its own prose sentences, normalized
// for matching: lower case, markdown emphasis dropped, code spans and quoted
// text replaced by placeholders.
func claimSentences(answer string, testCmds, buildCmds []string) []claimSentence {
	var out []claimSentence
	fence, planned, prevBlank := false, false, false
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = !fence
			continue
		}
		if fence || strings.HasPrefix(line, ">") {
			continue
		}
		if line == "" {
			prevBlank = true
			continue
		}
		body := listMarkerRe.ReplaceAllString(line, "")
		isList := body != line
		heading := strings.HasPrefix(line, "#") || strings.HasSuffix(strings.TrimRight(line, "* "), ":") ||
			(!isList && strings.HasPrefix(line, "**") && strings.HasSuffix(line, "**"))
		switch {
		case heading:
			planned = planHeadingRe.MatchString(strings.ToLower(line))
		case prevBlank && !isList:
			planned = false
		}
		prevBlank = false
		if uncheckedRe.MatchString(body) {
			continue
		}
		body = strings.TrimLeft(checkedRe.ReplaceAllString(body, ""), "# ")

		norm := strings.NewReplacer("’", "'", "**", "", "__", "", "*", "").Replace(body)
		norm = inlineCodeRe.ReplaceAllStringFunc(norm, func(span string) string {
			code := strings.TrimSpace(strings.Trim(span, "`"))
			return " " + commandToken(code, testCmds, buildCmds) + " "
		})
		// A command named without backticks. One-word commands are skipped:
		// they are often ordinary words.
		for _, set := range []struct {
			cmds []string
			tok  string
		}{{testCmds, tokTestCmd}, {buildCmds, tokBuildCmd}} {
			for _, c := range set.cmds {
				if len(strings.Fields(c)) > 1 {
					norm = strings.ReplaceAll(norm, c, " "+set.tok+" ")
				}
			}
		}
		norm = quotedRe.ReplaceAllString(norm, " "+tokQuote+" ")
		norm = strings.ToLower(norm)
		start := 0
		add := func(end int, question bool) {
			n := strings.Join(strings.Fields(norm[start:end]), " ")
			if n == "" {
				return
			}
			if question {
				n += "?"
			}
			out = append(out, claimSentence{raw: strings.TrimSpace(body), norm: n, planned: planned})
		}
		for _, m := range sentenceEndRe.FindAllStringIndex(norm, -1) {
			add(m[0], strings.Contains(norm[m[0]:m[1]], "?"))
			start = m[1]
		}
		add(len(norm), false)
	}
	return out
}

func commandToken(code string, testCmds, buildCmds []string) string {
	for _, c := range testCmds {
		if code == c {
			return tokTestCmd
		}
	}
	for _, c := range buildCmds {
		if code == c {
			return tokBuildCmd
		}
	}
	if testNameRe.MatchString(code) {
		return tokTestName
	}
	return tokCode
}

// claimContradiction is one claim the turn's recorded runs contradict.
type claimContradiction struct {
	role  projectcmd.Role
	claim string // the line of the answer that makes the claim
	fact  string // the measured fact, naming no expected result
}

const maxClaimQuote = 200

// contradictedClaims checks answer against this turn's recorded runs. At most
// one contradiction per check (test, build) is returned.
func (cs *CortexSession) contradictedClaims(answer string, turnStart int, input string) []claimContradiction {
	testCmds, buildCmds := cs.checkCommands(projectcmd.RoleTest), cs.checkCommands(projectcmd.RoleBuild)
	var out []claimContradiction
	done := map[projectcmd.Role]bool{}
	for _, c := range findStatusClaims(answer, testCmds, buildCmds) {
		if done[c.role] {
			continue
		}
		fact := ""
		if last := cs.lastRun(c.role); last >= 0 {
			if !c.ran && !c.subset {
				fact = cs.failedRunFact(c.role, last)
			}
		} else if c.role == projectcmd.RoleTest && (c.firstPerson || cs.receiptEdited) &&
			!cs.maybeVerifiedElsewhere(turnStart) && len(findStatusClaims(input, testCmds, buildCmds)) == 0 {
			fact = cs.noRunFact()
		}
		if fact != "" {
			done[c.role] = true
			out = append(out, claimContradiction{role: c.role, claim: strings.ToValidUTF8(truncate(c.text, maxClaimQuote), ""), fact: fact})
		}
	}
	return out
}

// checkCommands lists the command lines that are the project's check for
// role: the discovered command and every run of it recorded this turn. Nil
// when the project has no known command.
func (cs *CortexSession) checkCommands(role projectcmd.Role) []string {
	cmd, ok := cs.projectCommands.Get(role)
	if !ok || strings.TrimSpace(cmd.Cmd) == "" {
		return nil
	}
	var out []string
	for _, r := range cs.receiptModelBash {
		if r.role == string(role) {
			out = append(out, strings.TrimSpace(r.command))
		}
	}
	return append(out, strings.TrimSpace(cmd.Cmd))
}

// lastRun returns the index of the last recorded run of role that actually
// ran, or -1. A refused run has no result and is passed over.
func (cs *CortexSession) lastRun(role projectcmd.Role) int {
	for i := len(cs.receiptModelBash) - 1; i >= 0; i-- {
		if r := cs.receiptModelBash[i]; r.role == string(role) && r.notRun == "" {
			return i
		}
	}
	return -1
}

// failedRunFact states that the run at index last failed, or returns "" when
// it passed or when something since may have superseded it.
func (cs *CortexSession) failedRunFact(role projectcmd.Role, last int) string {
	run := cs.receiptModelBash[last]
	if run.exitCode == 0 || cs.receiptOpaqueAt > last+1 {
		return ""
	}
	for i, r := range cs.receiptModelBash {
		if r.notRun != "" || r.exitCode != 0 {
			continue
		}
		// Any check that passed after this one may have covered it (many
		// build commands run the tests, and a test run builds the code). A
		// different command line for the same check that passed since the
		// last edit leaves it open which of the two the claim is about.
		if i > last || (i >= cs.receiptEditAt && r.role == run.role && r.command != run.command) {
			return ""
		}
	}
	fact := "the last run of the project's " + string(role) + " command in this turn, `" + run.command + "`, exited " + strconv.Itoa(run.exitCode)
	if cs.receiptEditAt > last {
		fact += ", and it was not run again after the edits that followed"
	}
	return fact
}

// noRunFact states that no test run happened in this turn.
func (cs *CortexSession) noRunFact() string {
	cmd, ok := cs.projectCommands.Get(projectcmd.RoleTest)
	if !ok {
		return ""
	}
	for _, r := range cs.receiptModelBash {
		if r.role == string(projectcmd.RoleTest) {
			return "the project's test command, `" + r.command + "`, was refused in this turn and never ran, so its result is unknown"
		}
	}
	return "the project's test command, `" + strings.TrimSpace(cmd.Cmd) + "`, was not run in this turn, so its result is unknown"
}

// maybeVerifiedElsewhere reports whether anything other than a recorded test
// run could have tested the project: an unreadable command or a build this
// turn, or any run at all earlier in the session.
func (cs *CortexSession) maybeVerifiedElsewhere(turnStart int) bool {
	if cs.receiptOpaqueAt > 0 || cs.receiptRanEarlier || cs.lastRun(projectcmd.RoleBuild) >= 0 {
		return true
	}
	// A resumed session has its earlier turns in the transcript only.
	for _, m := range cs.Request.Messages[:min(turnStart, len(cs.Request.Messages))] {
		for _, call := range m.ToolCalls {
			if call.Function.Name == tools.FunctionAgent {
				return true
			}
			if call.Function.Name == tools.FunctionBash {
				if cmd, err := call.StringArg("command"); err != nil || !inertCommand(cmd) {
					return true
				}
			}
		}
	}
	return false
}

// noteClaimEvidence records what the claim check needs beyond the receipt's
// runs: whether and when the turn edited files, and when it ran something
// whose result the receipt cannot read. Called by coderDispatcher after each
// call.
func (cs *CortexSession) noteClaimEvidence(call ToolCall, outcome tools.BashOutcome) {
	runs := len(cs.receiptModelBash)
	if len(tools.MutatedPaths(call)) > 0 {
		cs.receiptEdited, cs.receiptEditAt = true, runs
	}
	switch call.Function.Name {
	case tools.FunctionAgent:
		// The subagent edits and runs commands of its own.
		cs.receiptEdited, cs.receiptEditAt, cs.receiptOpaqueAt = true, runs, runs+1
	case tools.FunctionBash:
		cmd, err := call.StringArg("command")
		if err != nil || !outcome.Ran || inertCommand(cmd) {
			return
		}
		if _, recorded := cs.receiptBashRole(cmd); !recorded {
			cs.receiptOpaqueAt = runs + 1
		}
	}
}

// inertCommand reports whether command is a single plain command that cannot
// have run the project's tests. Everything else might have.
func inertCommand(command string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return true
	}
	for _, f := range fields {
		if isShellControl(f) || strings.HasPrefix(f, "-exec") || strings.HasPrefix(f, "-ok") {
			return false
		}
	}
	switch fields[0] {
	case "ls", "cat", "head", "tail", "wc", "pwd", "grep", "rg", "find", "tree", "stat", "file", "which", "echo", "diff", "mkdir", "touch", "cp", "mv", "rm":
		return !strings.Contains(command, "\n")
	case "git":
		if len(fields) < 2 {
			return true
		}
		switch fields[1] {
		case "status", "diff", "log", "show", "branch":
			return !strings.Contains(command, "\n")
		}
	}
	return false
}

// claimReaskPrompt asks for a corrected answer. It states what was measured
// and never what the answer should conclude, so it cannot push the model from
// one unsupported claim to another.
func claimReaskPrompt(found []claimContradiction) string {
	var b strings.Builder
	b.WriteString("Harness check: your answer does not match what the harness measured.\n")
	for _, c := range found {
		fmt.Fprintf(&b, "- You wrote: \"%s\"\n  Measured: %s.\n", c.claim, c.fact)
	}
	b.WriteString("Without calling tools, write your complete final answer again so that it agrees with the measurement. Keep everything in it that is still true. State only results you saw in this conversation, and say plainly what is unfinished or unknown.")
	return b.String()
}

// checkClaims is the turn-end claim check. An answer with no contradicted
// claim is returned as it came, with no request sent. Otherwise the model is
// asked once, tools withheld, for a corrected answer: one that no longer
// makes the claim REPLACES the original (appending would leave the
// false claim standing in the reply), and in every other case — it repeats
// the claim, it comes back empty or cut off, the request fails — the original
// answer is kept and labeled. It never fails the turn.
//
// The outcome is left on cs.claimCheck for the receipt.
func (cs *CortexSession) checkClaims(ctx context.Context, send Sender, stats *loopStats, answer string, turnStart int, input string) string {
	found := cs.contradictedClaims(answer, turnStart, input)
	if len(found) == 0 {
		return answer
	}
	var quoted []string
	for _, c := range found {
		quoted = append(quoted, fmt.Sprintf("\"%s\" — but %s", c.claim, c.fact))
	}
	what := strings.Join(quoted, "; ")

	corrected, problem := cs.reaskClaims(ctx, send, stats, claimReaskPrompt(found))
	if problem == "" && cs.stillClaims(found, corrected) {
		problem = "asked once to correct it, the model repeated the claim"
	}
	if problem != "" {
		cs.claimCheck = claimCheckResult{contradiction: "answer contradicts the receipt: " + what + " (" + problem + ")"}
		return answer
	}
	// A loop firing's NEXT/DONE marker steers its scheduler; a rewrite that
	// dropped it must not change the schedule.
	if _, ok := parseLoopMarker(answer); ok {
		if _, kept := parseLoopMarker(corrected); !kept {
			trimmed := strings.TrimSpace(answer)
			corrected += "\n\n" + trimmed[strings.LastIndexByte(trimmed, '\n')+1:]
		}
	}
	cs.claimCheck = claimCheckResult{corrected: "answer corrected after one re-ask; it first said: " + what}
	return corrected
}

// stillClaims reports whether answer makes any claim about a check whose
// claim was just contradicted. It is stricter than contradictedClaims: told
// that the suite failed, an answer that now says only "the tests in x pass"
// and discloses nothing has narrowed the claim, not corrected it.
func (cs *CortexSession) stillClaims(found []claimContradiction, answer string) bool {
	claims := findStatusClaims(answer, cs.checkCommands(projectcmd.RoleTest), cs.checkCommands(projectcmd.RoleBuild))
	for _, c := range claims {
		for _, f := range found {
			// "I ran the tests" is true beside a failed run, and false when
			// none ran.
			if c.role == f.role && (!c.ran || cs.lastRun(c.role) < 0) {
				return true
			}
		}
	}
	return false
}

// reaskClaims makes the one bounded request, in the shape of the engine's
// other finalize rounds: tools withheld, reasoning off, usage counted. problem
// says why there is no usable answer.
func (cs *CortexSession) reaskClaims(ctx context.Context, send Sender, stats *loopStats, prompt string) (answer, problem string) {
	if ctx.Err() != nil {
		return "", "the turn was interrupted before the model could be asked to correct it"
	}
	req := cs.Request
	savedTools := req.Tools
	req.Tools = nil
	defer func() { req.Tools = savedTools }()
	defer disableEffortForSend(req)()
	cs.Append(Message{Role: RoleUser, Content: prompt})
	res, _, err := send.Send(ctx, req)
	if err != nil || res == nil || len(res.Choices) == 0 {
		return "", "the request to correct it failed"
	}
	accountUsage(stats, res, req.MaxTokens)
	msg := res.Choices[0].Message
	cs.Append(msg)
	// Prose around a tool call ("let me check the file") is not an answer.
	if len(msg.ToolCalls) > 0 || hasToolCallMarkup(msg.Content) {
		return "", "asked once to correct it, the model reached for a tool instead"
	}
	answer = strings.TrimSpace(msg.Content)
	if answer == "" {
		return "", "asked once to correct it, the model gave no answer"
	}
	if looksTruncated(answer) || (req.MaxTokens > 0 && res.Usage.CompletionTokens >= req.MaxTokens) {
		return "", "asked once to correct it, the model's answer was cut off"
	}
	return answer, ""
}

// claimCheckResult is the claim check's outcome for the receipt. At most one
// field is set; both are empty on a turn with nothing to correct.
type claimCheckResult struct {
	contradiction string // the label for an answer that still contradicts the receipt
	corrected     string // what a corrected answer first claimed
}
