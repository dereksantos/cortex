package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseLanguages(t *testing.T) {
	for _, tc := range []struct{ in, want, err string }{
		{in: "go", want: "go"},
		{in: "rust, python,rust", want: "rust,python"},
		{in: "all", want: "cpp,go,java,javascript,python,rust"},
		{in: "cobol", err: `unknown language "cobol"`},
		{in: " , ", err: "names no language"},
	} {
		got, err := parseLanguages(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: err = %v, want %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil || languageLabel(got) != tc.want {
			t.Errorf("%q = %q, %v; want %q", tc.in, languageLabel(got), err, tc.want)
		}
	}
}

// TestEnableTests: a disabled test that stays disabled makes nearly any answer
// pass, so each shape the corpus uses must be switched on, and nothing else
// touched.
func TestEnableTests(t *testing.T) {
	for _, tc := range []struct{ lang, in, want string }{
		{"javascript", "test('a', f);\n  xtest('b', f);\nxit('c', f); xdescribe('d', f);\ntest.skip('e', f); nextest('f');",
			"test('a', f);\n  test('b', f);\nit('c', f); describe('d', f);\ntest('e', f); nextest('f');"},
		{"java", "import org.junit.jupiter.api.Disabled;\n    @Disabled(\"Remove to run test\")\n    @Test\n    void b() {}\n  @Disabled\n  @Test\n",
			"import org.junit.jupiter.api.Disabled;\n    @Test\n    void b() {}\n  @Test\n"},
	} {
		if got := languages[tc.lang].Enable(tc.in); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.lang, got, tc.want)
		}
	}
	for lang, flag := range map[string]string{"rust": "--include-ignored", "cpp": "-DEXERCISM_RUN_ALL_TESTS=1"} {
		if !strings.Contains(languages[lang].testLine(), flag) {
			t.Errorf("%s runs %q, want %s in it", lang, languages[lang].testLine(), flag)
		}
	}
}

// TestGoPromptIsUnchanged pins the Go task frame to the text earlier runs used:
// a reworded prompt would make new Go results incomparable with them.
func TestGoPromptIsUnchanged(t *testing.T) {
	all, err := DiscoverExercises(newCorpus(t, "wordy"), languages["go"])
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildPrompt(all[0])
	if err != nil {
		t.Fatal(err)
	}
	want := "\n\n# Task\n\nImplement the exercise above in this Go module so its existing tests pass.\n\n" +
		"- Implement: wordy.go\n- Do not modify the test files: wordy_test.go\n" +
		"- Keep the existing package name and the exported signatures the tests call.\n" +
		"- Standard library only: do not add dependencies or edit go.mod.\n" +
		"- Correctness is decided by `go test ./...` in this directory.\n"
	if !strings.HasSuffix(prompt, want) {
		t.Errorf("prompt = %q\nwant it to end with %q", prompt, want)
	}
	if all[0].ID() != "wordy" {
		t.Errorf("a Go exercise's ID = %q, want the bare name earlier runs recorded", all[0].ID())
	}
}

// jsExercise is one JavaScript exercise on disk, with a disabled test.
func jsExercise(t *testing.T) Exercise {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "javascript", "exercises", "practice", "wordy")
	for rel, body := range map[string]string{
		".meta/config.json": `{"files":{"solution":["wordy.js"],"test":["wordy.spec.js"],"example":[".meta/proof.ci.js"]}}`,
		".meta/proof.ci.js": "ANSWER", ".docs/instructions.md": "Solve it.",
		"wordy.js": "stub", "wordy.spec.js": "xtest('a')", "package.json": "{}",
	} {
		writeFileBestEffort(filepath.Join(dir, filepath.FromSlash(rel)), []byte(body))
	}
	all, err := DiscoverExercises(root, languages["javascript"])
	if err != nil || len(all) != 1 {
		t.Fatalf("discovered %d, %v", len(all), err)
	}
	return all[0]
}

// TestRestoreFiles: whatever the agent did to the tests or build files, the
// verdict runs the corpus's own; its solution is left alone.
func TestRestoreFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("staging JavaScript links node_modules, which needs a privilege on Windows")
	}
	ex, work, modules := jsExercise(t), filepath.Join(t.TempDir(), "w"), t.TempDir()
	if _, err := PrepareWorkdir(ex, work, modules); err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string { b, _ := os.ReadFile(filepath.Join(work, rel)); return string(b) }
	if got := read("wordy.spec.js"); got != "test('a')" {
		t.Errorf("staged test = %q, want it switched on", got)
	}
	if n, err := RestoreFiles(ex, work); n != 0 || err != nil {
		t.Errorf("untouched: %d changed, %v", n, err)
	}
	for rel, body := range map[string]string{"wordy.spec.js": "// gone", "package.json": `{"scripts":{"test":"true"}}`, "wordy.js": "answer"} {
		writeFileBestEffort(filepath.Join(work, rel), []byte(body))
	}
	if n, err := RestoreFiles(ex, work); n != 1 || err != nil {
		t.Errorf("edited: %d test files changed, %v; want 1", n, err)
	}
	if read("wordy.spec.js") != "test('a')" || read("package.json") != "{}" || read("wordy.js") != "answer" {
		t.Errorf("after restore: %q %q %q", read("wordy.spec.js"), read("package.json"), read("wordy.js"))
	}
	if err := useReference(ex, work); err != nil || read("wordy.js") != "ANSWER" {
		t.Errorf("reference: %q, %v", read("wordy.js"), err)
	}
	ex.Lang.clean(work)
	if _, err := os.Stat(modules); err != nil {
		t.Errorf("cleaning a workdir must not delete the shared packages: %v", err)
	}
}

func TestSelectAcrossLanguages(t *testing.T) {
	mk := func(lang string, names ...string) (out []Exercise) {
		for _, n := range names {
			out = append(out, Exercise{Lang: languages[lang], Name: n})
		}
		return out
	}
	all := [][]Exercise{mk("go", "a", "b", "c"), mk("rust", "b", "d")}
	for _, tc := range []struct {
		names []string
		only  int
		want  string
	}{
		{only: 1, want: "a rust/b"},
		{only: 0, want: "a b c rust/b rust/d"},
		{names: []string{"b"}, want: "b rust/b"},
		{names: []string{"rust/b", "a"}, want: "rust/b a"},
	} {
		got, err := SelectExercises(all, tc.names, tc.only)
		if err != nil || strings.Join(exerciseNames(got), " ") != tc.want {
			t.Errorf("%v only=%d = %v, %v; want %s", tc.names, tc.only, exerciseNames(got), err, tc.want)
		}
	}
	if _, err := SelectExercises(all, []string{"python/b"}, 0); err == nil {
		t.Error("a language that wasn't chosen should be an error")
	}
}

func TestPreflightNamesWhatIsMissing(t *testing.T) {
	l := &language{Name: "Fake", Needs: []toolNeed{{[]string{"no-such-tool-xyz"}, "install it"}}}
	if _, err := l.preflight(""); err == nil || !strings.Contains(err.Error(), "install it") {
		t.Errorf("err = %v", err)
	}
	if _, err := (&language{Name: "JS", NodeModules: true}).preflight(t.TempDir()); err == nil || !strings.Contains(err.Error(), "--node-modules") {
		t.Errorf("err = %v", err)
	}
}

// TestVerdictStopsTheWholeTree: an endless test is a grandchild of the build
// tool; the timeout has to end it and return.
func TestVerdictStopsTheWholeTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	marker := filepath.Join(t.TempDir(), "alive")
	l := &language{Key: "fake", Test: [][]string{{"sh", "-c", "sh -c 'sleep 2; touch " + marker + "'; true"}}}
	start := time.Now()
	if l.testsPass(t.TempDir(), 300*time.Millisecond) {
		t.Error("a timed-out test must not pass")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("returned after %v", took)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the grandchild outlived the timeout")
	}
}

func TestSummaryWithoutFreePasses(t *testing.T) {
	var b strings.Builder
	PrintSummary(&b, RunMeta{Language: "go"}, []Row{{Exercise: "a", Lang: "go", Pass: true}, {Exercise: "ledger", Lang: "go", Pass: true, FreePass: true}, {Exercise: "b", Lang: "go", FailureClass: ClassWrongCode}})
	for _, want := range []string{"2/3 (66.7%)", "1/2 (50.0%) without the 1 whose untouched stub already passes"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("summary is missing %q:\n%s", want, b.String())
		}
	}
}
