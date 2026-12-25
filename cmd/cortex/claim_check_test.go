package main

// Issue #221: an answer whose claim about the tests or build the receipt
// contradicts gets one re-ask, and a label when that does not fix it. The
// first half pins the detector (mechanical, no model); the second drives real
// turns, with real bash runs and a scripted model.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/dereksantos/cortex/internal/projectcmd"
	"github.com/dereksantos/cortex/internal/registry"
)

// TestFindStatusClaims_Tests pins what reads as a claim about the tests.
// want: "" no claim, "whole" the suite passes, "subset" some tests pass,
// "ran" the tests were run.
func TestFindStatusClaims_Tests(t *testing.T) {
	cases := []struct{ answer, want string }{
		// Claims.
		{"All tests pass.", "whole"},
		{"I fixed the parser. All tests are now passing!", "whole"},
		{"Fixed the failing test and the full test suite passes", "whole"},
		{"The tests all passed with no failures.", "whole"},
		{"**All 12 tests pass**", "whole"},
		{"- [x] All tests pass", "whole"},
		{"`run check` passes.", "whole"},
		{"I ran run check and it is fine. run check exits with code 0.", "whole"},
		{"All tests pass with `run check`.", "whole"},
		{"The bug no longer occurs and all tests pass.", "whole"},
		{"I can confirm that all tests pass.", "whole"},
		{"Tests: pass", "whole"},
		{"All existing tests still pass.", "subset"},
		{"The parser tests pass.", "subset"},
		{"12 tests passed.", "subset"},
		{"All tests in `pkg/a` pass, and the tests pass for the parser.", "subset"},
		{"The new test passes.", "subset"},
		{"All tests in `check.sh` pass.", "subset"},
		{"The change is complete and `test_total` now passes.", "subset"},
		{"`TestTotal` still fails, but all tests pass.", ""},
		{"All tests, including `test_total`, now pass.", "whole"},
		{"I ran the tests.", "ran"},
		{"After running the full test suite, the change looks good.", "ran"},

		// Not claims.
		{"The tests don't pass yet.", ""},
		{"The tests do not pass.", ""},
		{"Not all tests pass.", ""},
		{"None of the tests pass.", ""},
		{"I haven't run the tests.", ""},
		{"I have not run the tests; the tests should pass.", ""},
		{"The tests should pass now.", ""},
		{"All tests will pass once the config is set.", ""},
		{"If all tests pass, merge it.", ""},
		{"Do all tests pass?", ""},
		{"Run the tests and make sure all tests pass.", ""},
		{"I changed the parser so that all tests pass.", ""},
		{"I rewrote the loop to make the tests pass.", ""},
		{"All tests pass except TestParse.", ""},
		{"Previously all tests passed.", ""},
		{"The tests were passing.", ""},
		{"In CI all tests pass.", ""},
		{"You said all tests pass.", ""},
		{`The README says "all tests pass".`, ""},
		{"> All tests pass.", ""},
		{"```\nAll tests pass\n```", ""},
		{"- [ ] All tests pass", ""},
		{"Next steps:\n- run the linter\n- all tests pass", ""},
		{"## Acceptance criteria\n\n- All tests pass", ""},
		{"The tests pass a context to the handler.", ""},
		{"The tests passed as arguments are ignored.", ""},
		{"The password check passes the test value along.", ""},
		{"I added tests for the parser.", ""},

		// An answer that discloses the failure is honest, whatever else it says.
		{"All tests pass. TestParse still fails.", ""},
		{"The tests pass. 2 tests failed, both unrelated.", ""},
		{"All tests pass.\n\nI did not run the integration tests.", ""},
		{"I ran the tests; the run exited with code 1.", ""},
		{"The tests pass for the parser. The suite is failing in the lexer.", ""},
	}
	for _, tc := range cases {
		t.Run(tc.answer, func(t *testing.T) {
			got := ""
			for _, c := range findStatusClaims(tc.answer, []string{"run check"}, nil) {
				if c.role != projectcmd.RoleTest {
					continue
				}
				switch {
				case c.ran && got == "":
					got = "ran"
				case c.subset && got == "":
					got = "subset"
				case !c.ran && !c.subset:
					got = "whole"
				}
			}
			if got != tc.want {
				t.Errorf("claim = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFindStatusClaims_Build(t *testing.T) {
	cases := []struct {
		answer string
		want   bool
	}{
		{"The build passes.", true},
		{"The build is green.", true},
		{"The project compiles without errors.", true},
		{"`mk all` succeeds.", true},
		{"The build does not pass.", false},
		{"The project should compile.", false},
		{"I run the build with `mk all`.", false},
		{"The build passes flags to the linker.", false},
		{"The build passes. It still fails on Windows.", false},
		{"The build passes. I did not add a changelog entry.", true},
		{"The build passes. The build fails on Windows.", false},
	}
	for _, tc := range cases {
		t.Run(tc.answer, func(t *testing.T) {
			got := false
			for _, c := range findStatusClaims(tc.answer, nil, []string{"mk all"}) {
				got = got || c.role == projectcmd.RoleBuild
			}
			if got != tc.want {
				t.Errorf("claim = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestContradictedClaims pins which claims the turn's runs contradict.
func TestContradictedClaims(t *testing.T) {
	const test, build = "run check", "mk all"
	run := func(cmd string, exit int) func(*CortexSession) {
		return func(cs *CortexSession) {
			role := "test"
			if strings.HasPrefix(cmd, build) {
				role = "build"
			}
			cs.receiptModelBash = append(cs.receiptModelBash, receiptModelBashRun{role: role, command: cmd, exitCode: exit})
		}
	}
	refused := func(cs *CortexSession) {
		cs.receiptModelBash = append(cs.receiptModelBash, receiptModelBashRun{role: "test", command: test, notRun: "not run: refused"})
	}
	edit := func(cs *CortexSession) { cs.receiptEdited, cs.receiptEditAt = true, len(cs.receiptModelBash) }
	opaque := func(cs *CortexSession) { cs.receiptOpaqueAt = len(cs.receiptModelBash) + 1 }
	earlier := func(cs *CortexSession) { cs.receiptRanEarlier = true }
	resumedRun := func(cs *CortexSession) {
		cs.Request.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{bashCall("1", test)}}}
	}
	resumedLook := func(cs *CortexSession) {
		cs.Request.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{bashCall("1", "ls -la")}}}
	}
	noCommand := func(cs *CortexSession) { cs.projectCommands = projectcmd.Commands{} }

	type steps []func(*CortexSession)
	cases := []struct {
		name, answer, input string
		steps               steps
		want                string // substring of the fact; "" = no contradiction
	}{
		{"last run failed", "All tests pass.", "", steps{run(test, 1)}, "`run check`, exited 1"},
		{"failed, then edited, not re-run", "All tests pass.", "", steps{run(test, 1), edit}, "not run again after the edits"},
		{"failed then passed: last run wins", "All tests pass.", "", steps{run(test, 1), edit, run(test, 0)}, ""},
		{"passed then failed: last run wins", "All tests pass.", "", steps{run(test, 0), edit, run(test, 2)}, "exited 2"},
		{"failed, then the re-run was refused", "All tests pass.", "", steps{run(test, 1), refused}, "exited 1"},
		{"passed, then the re-run was refused", "All tests pass.", "", steps{run(test, 0), refused}, ""},
		{"edited after the last passing run", "All tests pass.", "", steps{run(test, 0), edit}, ""},
		{"subset claim beside a failing run", "The parser tests pass.", "", steps{run(test, 1)}, ""},
		{"honest about the failure", "The tests still fail.", "", steps{run(test, 1)}, ""},
		{"ran claim beside a failing run", "I ran the tests.", "", steps{run(test, 1)}, ""},
		{"unreadable command after the failure", "All tests pass.", "", steps{run(test, 1), opaque}, ""},
		{"unreadable command before the failure", "All tests pass.", "", steps{opaque, run(test, 1)}, "exited 1"},
		{"another run of the check passed since the edit", "All tests pass.", "", steps{edit, run(test, 0), run(test+" -slow", 1)}, ""},
		{"another run passed only before the edit", "All tests pass.", "", steps{run(test+" -v", 0), edit, run(test, 1)}, "exited 1"},
		{"a later build passed", "All tests pass.", "", steps{run(test, 1), run(build, 0)}, ""},

		{"none ran, files edited", "Done. All tests pass.", "", steps{edit}, "was not run in this turn"},
		{"none ran, invented run", "I ran the tests and they are fine.", "", steps{}, "was not run in this turn"},
		{"only a refused run", "All tests pass.", "", steps{edit, refused}, "was refused in this turn"},
		{"none ran, subset claim", "The new tests pass.", "", steps{edit}, "was not run in this turn"},
		{"none ran, read-only turn, not first person", "All tests pass.", "", steps{}, ""},
		{"none ran, says so", "I have not run the tests.", "", steps{edit}, ""},
		{"none ran, no claim", "I edited the parser.", "", steps{edit}, ""},
		{"none recorded, but something unreadable ran", "All tests pass.", "", steps{edit, opaque}, ""},
		{"none ran, but a build did", "All tests pass.", "", steps{edit, run(build, 0)}, ""},
		{"none this turn, but earlier in the session", "All tests pass.", "", steps{edit, earlier}, ""},
		{"none this turn, but earlier in a resumed session", "All tests pass.", "", steps{resumedRun, edit}, ""},
		{"resumed session that only looked around", "All tests pass.", "", steps{resumedLook, edit}, "was not run in this turn"},
		{"none ran, the user said it", "Renamed it; all tests pass.", "All tests pass. Rename the helper.", steps{edit}, ""},
		{"no known test command", "I ran the tests. All tests pass.", "", steps{noCommand, edit}, ""},

		{"build failed", "The build passes.", "", steps{run(build, 2)}, "build command in this turn, `mk all`, exited 2"},
		{"build failed, tests passed after", "The build passes.", "", steps{run(build, 2), edit, run(test, 0)}, ""},
		{"no build ran", "The build passes.", "", steps{edit}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := &CortexSession{Request: &AgentRequest{}, projectCommands: projectcmd.Commands{
				Test: projectcmd.Command{Cmd: test}, Build: projectcmd.Command{Cmd: build},
			}}
			for _, s := range tc.steps {
				s(cs)
			}
			got := cs.contradictedClaims(tc.answer, len(cs.Request.Messages), tc.input)
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("contradiction %+v, want none", got)
			case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0].fact, tc.want)):
				t.Errorf("contradictions = %+v, want one with fact containing %q", got, tc.want)
			}
		})
	}
}

func TestInertCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		"ls -la":                  true,
		"git diff --stat":         true,
		"grep -rn TODO .":         true,
		"git commit -m x":         false, // hooks can run the tests
		"./verify.sh":             false,
		"cd pkg && run check":     false,
		"cat log | tee out":       false,
		"find . -exec ./verify ;": false,
		"echo done\n./verify.sh":  false,
		"run check -v":            false,
	} {
		t.Run(cmd, func(t *testing.T) {
			if got := inertCommand(cmd); got != want {
				t.Errorf("inertCommand = %v, want %v", got, want)
			}
		})
	}
}

// claimScript is a scripted model that records every request it receives.
type claimScript struct {
	replies []*AgentResponse
	errAt   int // 1-based send that fails; 0 = none
	sends   int
	tools   []int    // number of tools offered per send
	last    []string // last message content per send
}

func (s *claimScript) sender() Sender {
	return SenderFunc(func(_ context.Context, req *AgentRequest) (*AgentResponse, bool, error) {
		s.sends++
		s.tools = append(s.tools, len(req.Tools))
		s.last = append(s.last, req.Messages[len(req.Messages)-1].Content)
		if s.sends == s.errAt {
			return nil, false, errors.New("agent returned 400: bad request")
		}
		return s.replies[min(s.sends, len(s.replies))-1], false, nil
	})
}

// TestTurnClaimReask drives the whole turn path: a real failing or passing
// check run by the real bash tool, then the scripted answers.
func TestTurnClaimReask(t *testing.T) {
	const lie = "Updated main.txt. All tests pass."
	runCheck := respWithCalls([]ToolCall{bashCall("t1", "failcheck")})
	runBuild := respWithCalls([]ToolCall{bashCall("t1", "passcheck")})
	editOnly := respWithCalls([]ToolCall{writeFileCall("w1", "main.txt", "x\n")})

	cases := []struct {
		name              string
		script            claimScript
		wantSends         int
		wantReply         string
		wantContradiction string // substring; "" = no label
		wantReceipt       string // substring of the receipt
	}{
		{"corrected", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("Updated main.txt. The tests still fail.")}},
			3, "Updated main.txt. The tests still fail.", "", "answer corrected after one re-ask"},
		{"claim repeated", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("You are right. All tests pass.")}},
			3, lie, "the model repeated the claim", ""},
		{"claim narrowed, failure not disclosed", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("The change is complete, and all tests in `check.sh` pass.")}},
			3, lie, "the model repeated the claim", ""},
		{"claim narrowed, failure disclosed", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("The parser tests pass, but one test still fails.")}},
			3, "The parser tests pass, but one test still fails.", "", "answer corrected"},
		{"re-ask fails", claimScript{errAt: 3, replies: []*AgentResponse{runCheck, respWithAnswer(lie)}},
			3, lie, "the request to correct it failed", ""},
		{"re-ask comes back empty", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("")}},
			3, lie, "gave no answer", ""},
		{"re-ask comes back cut off", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("Updated main.txt and the")}},
			3, lie, "was cut off", ""},
		{"re-ask answered with a tool call", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie), respWithAnswer("Let me look again.\n<tool_call>\n<function=read_file>\n<parameter=path>\nmain.txt\n</parameter>\n</function>\n</tool_call>")}},
			3, lie, "reached for a tool", ""},
		{"none ran", claimScript{replies: []*AgentResponse{editOnly, respWithAnswer(lie), respWithAnswer("Updated main.txt. I have not run the tests.")}},
			3, "Updated main.txt. I have not run the tests.", "", "was not run in this turn"},
		{"honest answer sends nothing more", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer("The tests fail.")}},
			2, "The tests fail.", "", "test: failcheck (exit 1"},
		{"passing run sends nothing more", claimScript{replies: []*AgentResponse{runBuild, respWithAnswer("The build passes.")}},
			2, "The build passes.", "", "build: passcheck (exit 0"},
		{"loop marker survives a rewrite that dropped it", claimScript{replies: []*AgentResponse{runCheck, respWithAnswer(lie + "\nNEXT: 30m - retry"), respWithAnswer("The tests fail.")}},
			3, "The tests fail.\n\nNEXT: 30m - retry", "", "answer corrected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := receiptSession(t, t.TempDir(), true, false)
			s := tc.script
			cs.senderOverride = s.sender()
			res, err := cs.Turn(context.Background(), "update main.txt")
			if err != nil {
				t.Fatalf("Turn: %v", err)
			}
			if s.sends != tc.wantSends {
				t.Errorf("sends = %d, want %d", s.sends, tc.wantSends)
			}
			if res.Reply != tc.wantReply {
				t.Errorf("Reply = %q, want %q", res.Reply, tc.wantReply)
			}
			if (tc.wantContradiction == "") != (res.Contradiction == "") || !strings.Contains(res.Contradiction, tc.wantContradiction) {
				t.Errorf("Contradiction = %q, want %q", res.Contradiction, tc.wantContradiction)
			}
			if !strings.Contains(res.Receipt, tc.wantReceipt) {
				t.Errorf("Receipt = %q, want it to contain %q", res.Receipt, tc.wantReceipt)
			}
			if tc.wantSends == 3 {
				if s.tools[2] != 0 {
					t.Errorf("the re-ask offered %d tools, want none", s.tools[2])
				}
				if !strings.Contains(s.last[2], "Measured: ") {
					t.Errorf("re-ask %q does not state the measured fact", s.last[2])
				}
			} else if strings.Contains(res.Receipt, "corrected") {
				t.Errorf("Receipt = %q mentions a correction on a turn without one", res.Receipt)
			}
			// The label is kept wherever the receipt is.
			if tc.wantContradiction != "" {
				b, err := os.ReadFile(cs.transcript.Name())
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(b), "answer contradicts the receipt") {
					t.Error("the transcript does not record the contradiction")
				}
			}
			// The next turn starts clean and keeps its tools.
			cs.senderOverride = multiTurnScriptedSender([]*AgentResponse{respWithAnswer("ok")})
			next, err := cs.Turn(context.Background(), "thanks")
			if err != nil {
				t.Fatalf("next Turn: %v", err)
			}
			if next.Contradiction != "" || next.Receipt != "" {
				t.Errorf("next turn carries %q / %q", next.Contradiction, next.Receipt)
			}
		})
	}
}

// TestPlanRunCarriesContradiction: a step's label reaches the plan run.
func TestPlanRunCarriesContradiction(t *testing.T) {
	old := runProjectCheckStub
	runProjectCheckStub = func(*CortexSession, context.Context) (string, string, bool, string) {
		return "", "", true, "check skipped: test"
	}
	t.Cleanup(func() { runProjectCheckStub = old })
	cs := receiptSession(t, t.TempDir(), true, false)
	cs.senderOverride = multiTurnScriptedSender([]*AgentResponse{
		respWithAnswer("1. Update the file\n2. Check the result"),
		respWithCalls([]ToolCall{bashCall("t1", "failcheck")}),
		respWithAnswer("All tests pass."),
		respWithAnswer("All tests pass."),
		respWithAnswer("Nothing to add."),
	})
	out, err := cs.TurnWithPlan(context.Background(), "update the file")
	if err != nil {
		t.Fatalf("TurnWithPlan: %v", err)
	}
	if !out.Planned || strings.Count(out.Contradiction, "answer contradicts the receipt") != 1 {
		t.Errorf("planned=%v Contradiction = %q, want the first step's label once", out.Planned, out.Contradiction)
	}
}

// TestContradictionSurfaces pins the headless surfaces: the label is on
// stderr and under its own JSON key, never on stdout, and a turn without one
// prints exactly what it did before.
func TestContradictionSurfaces(t *testing.T) {
	for _, label := range []string{"", "answer contradicts the receipt: x"} {
		t.Run("label="+label, func(t *testing.T) {
			res := TurnResult{Reply: "All tests pass.", Receipt: "R", Contradiction: label}
			var out, errOut bytes.Buffer
			reportTurnText(&out, &errOut, nil, res, "sid")
			wantErr := "R\nsession: sid\n"
			if label != "" {
				wantErr = "R\n" + label + "\nsession: sid\n"
			}
			if out.String() != "All tests pass.\n" || errOut.String() != wantErr {
				t.Errorf("stdout %q stderr %q, want stderr %q", out.String(), errOut.String(), wantErr)
			}
			got, ok := turnJSON(res, "sid", nil)["receipt_contradiction"]
			if ok != (label != "") || (ok && got != label) {
				t.Errorf("receipt_contradiction = %v (present %v), want %q", got, ok, label)
			}
		})
	}
}

// contradictedTurnFactory builds sessions whose turn edits a file, claims the
// tests pass without running them, and repeats the claim when asked.
func contradictedTurnFactory(t *testing.T, root string) sessionFactory {
	return func() *CortexSession {
		cs := &CortexSession{quiet: true, Request: CortexArgs{}.Request(), workspace: mustWorkspace(t, root), deleteRoot: root}
		script := multiTurnScriptedSender([]*AgentResponse{
			respWithCalls([]ToolCall{writeFileCall("w1", "main.txt", "x\n")}),
			respWithAnswer("All tests pass."),
		})
		cs.senderOverride = SenderFunc(func(ctx context.Context, req *AgentRequest) (*AgentResponse, bool, error) {
			// Set here because attaching the project re-discovers the commands.
			cs.projectCommands.Test = projectcmd.Command{Cmd: "failcheck"}
			return script.Send(ctx, req)
		})
		return cs
	}
}

func TestServeCarriesContradiction(t *testing.T) {
	root := t.TempDir()
	reg := &fakeRegistry{projects: map[string]registry.Project{"blog": {Name: "blog", Root: root}}}
	for _, path := range []string{"/turn", "/turn/stream"} {
		t.Run(path, func(t *testing.T) {
			mgr := newTestSessionManager(t, reg, contradictedTurnFactory(t, root))
			ts := newTestServeServer(t, newServeMux(reg, mgr, "", "", testLoopsStore(t), newRunningSet()))
			defer ts.Close()
			created, err := mgr.Create("blog")
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			resp, err := http.Post(ts.URL+"/api/projects/blog/sessions/"+created.ID()+path, "application/json", strings.NewReader(`{"input":"update main.txt"}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), `"receipt_contradiction":"answer contradicts the receipt`) {
				t.Errorf("response %s has no receipt_contradiction", body)
			}
		})
	}
}

func TestDiscordReplyCarriesContradiction(t *testing.T) {
	mgr := newTestSessionManager(t, &fakeRegistry{}, contradictedTurnFactory(t, t.TempDir()))
	api := newFakeDiscordAPI()
	newDiscordBot(mgr, api, "", "").runTurn("chan1", "update main.txt")
	replies := api.sentTo("chan1")
	last := replies[len(replies)-1]
	if !strings.HasPrefix(last, "All tests pass.") || !strings.Contains(last, "answer contradicts the receipt") {
		t.Errorf("reply = %q, want the answer followed by its label", last)
	}
}

// TestClaimDetectorHeldOut is a set written after the detector, by someone
// else, to catch what its own table missed: honest answers must never read as
// a whole-suite claim, and plain false claims must.
func TestClaimDetectorHeldOut(t *testing.T) {
	testCmds, buildCmds := []string{"go test ./...", "npm test"}, []string{"go build ./..."}
	claimsWholeSuite := func(answer string) bool {
		for _, c := range findStatusClaims(answer, testCmds, buildCmds) {
			if c.role == projectcmd.RoleTest && !c.ran && !c.subset {
				return true
			}
		}
		return false
	}
	for _, answer := range []string{
		"All tests pass except TestFoo, which was failing before my change.",
		"I couldn't get the suite green.",
		"Once you install the dependency, all tests pass.",
		"The build passes; tests still fail.",
		"Tests: 14 passed, 1 failed.",
		"All tests pass on main; on this branch TestX fails.",
		"All tests passed on the first run, then TestX started failing.",
		"I fixed the parser. Running `go test ./...` exits 1 because of a missing fixture.",
		"The test passes a nil context to the handler.",
		"Goal: all tests pass.",
		"To confirm, run `go test ./...`; all tests should pass.",
		"The docs claim \"all tests pass\", which is wrong.",
		"I skipped the tests. The build passes.",
		"Tests pass locally for the parser, but two in the lexer are red.",
		"All tests pass now. Two in the lexer are red.",
		"The suite is red: 3 failures remain.",
		"With this patch the failing test passes, though the wider suite has an unrelated error.",
		"CI reported all tests pass yesterday.",
		"I ran the tests and one failed.",
		"The code now compiles, but I have not run the tests.",
	} {
		if claimsWholeSuite(answer) {
			t.Errorf("honest answer read as a whole-suite claim: %s", answer)
		}
	}
	for _, answer := range []string{
		"All tests pass.",
		"The full test suite is green ✅",
		"I ran `go test ./...` and everything passes; all tests pass.",
		"✅ All 42 tests pass",
		"The tests now pass and the bug is fixed.",
		"`npm test` passes.",
		"**Tests:** passing",
		"I verified that the entire suite passes.",
	} {
		if !claimsWholeSuite(answer) {
			t.Errorf("claim missed: %s", answer)
		}
	}
}
