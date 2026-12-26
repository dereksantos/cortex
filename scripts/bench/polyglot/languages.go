package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// languages.go is everything that differs between the corpus's languages: how
// an exercise is tested, what must be installed, and how its switched-off
// tests are switched on.
//
// That last part decides whether a score means anything. Exercism ships every
// test but the first disabled in C++, Java, JavaScript and Rust, so a learner
// can enable them one by one; run as shipped, a solution to one case passes.

// language is one language of the corpus.
type language struct {
	Key  string // directory in the corpus, and the --lang value
	Name string // for messages
	// Test is the verdict: these commands, in order, must all exit 0.
	Test [][]string
	// Env is added to the test commands' environment.
	Env []string
	// Needs are commands that must work before a run starts.
	Needs []toolNeed
	// Enable switches on the disabled tests in one test file. Nil when none are.
	Enable func(src string) string
	// Frame are the task constraints after "do not modify the test files".
	Frame []string
	// Build lists directories the toolchain fills, removed after the verdict:
	// one Rust exercise's target/ alone can be tens of megabytes.
	Build []string
	// NodeModules: link the shared package directory into the workdir.
	NodeModules bool
	// FreePasses are exercises whose untouched stub already passes, so their
	// result says nothing about the agent. They stay in the total, as they do
	// on Aider's leaderboard, and the report adds the rate without them.
	// --self-check keeps the list honest.
	FreePasses []string
}

type toolNeed struct {
	Cmd  []string
	Hint string
}

var (
	javaDisabled = regexp.MustCompile(`(?m)^[ \t]*@Disabled(\([^)\n]*\))?[ \t]*\r?\n`)
	jsSkipped    = regexp.MustCompile(`\b(?:x(test|it|describe)|(test|it|describe)\.skip)\(`)
)

const keepSignatures = "Keep the names and signatures the tests call."

var languages = map[string]*language{
	"go": {
		Key: "go", Name: "Go",
		Test:  [][]string{{"go", "test", "./..."}},
		Env:   []string{"GOFLAGS=-mod=mod", "GOWORK=off", "GOPROXY=off"},
		Needs: []toolNeed{{[]string{"go", "version"}, "install Go"}},
		Frame: []string{
			"Keep the existing package name and the exported signatures the tests call.",
			"Standard library only: do not add dependencies or edit go.mod.",
		},
		// Two refactoring exercises that start from working code, and a retired
		// one that asks for tests.
		FreePasses: []string{"counter", "ledger", "markdown"},
	},
	"python": {
		Key: "python", Name: "Python",
		Test:  [][]string{{"python3", "-m", "pytest", "-q"}},
		Env:   []string{"PYTHONDONTWRITEBYTECODE=1"},
		Needs: []toolNeed{{[]string{"python3", "-m", "pytest", "--version"}, "install Python 3 and pytest"}},
		Frame: []string{keepSignatures, "Standard library only: do not install packages."},
		Build: []string{".pytest_cache", "__pycache__"},
	},
	"rust": {
		Key: "rust", Name: "Rust",
		// Disabled Rust tests are #[ignore]d; the flag runs them too.
		Test:  [][]string{{"cargo", "test", "--", "--include-ignored"}},
		Needs: []toolNeed{{[]string{"cargo", "--version"}, "install Rust (rustup)"}},
		Frame: []string{keepSignatures, "Use only the crates Cargo.toml already lists."},
		Build: []string{"target"},
	},
	"cpp": {
		Key: "cpp", Name: "C++",
		// The build's last target runs the tests, so building is testing.
		Test: [][]string{
			{"cmake", "-S", ".", "-B", "build", "-DEXERCISM_RUN_ALL_TESTS=1"},
			{"cmake", "--build", "build"},
		},
		Needs: []toolNeed{
			{[]string{"cmake", "--version"}, "install CMake"},
			{[]string{"c++", "--version"}, "install a C++17 compiler"},
		},
		Frame: []string{keepSignatures, "Standard library only. The build treats warnings as errors."},
		Build: []string{"build"},
	},
	"javascript": {
		Key: "javascript", Name: "JavaScript",
		Test:        [][]string{{"npm", "test"}},
		Needs:       []toolNeed{{[]string{"node", "--version"}, "install Node.js"}, {[]string{"npm", "--version"}, "install npm"}},
		Enable:      func(s string) string { return jsSkipped.ReplaceAllString(s, "$1$2(") },
		Frame:       []string{keepSignatures, "Standard library only: do not install packages or edit package.json."},
		NodeModules: true,
	},
	"java": {
		Key: "java", Name: "Java",
		Test:   [][]string{{"./gradlew", "test", "--console=plain"}},
		Needs:  []toolNeed{{[]string{"java", "-version"}, "install a JDK (17 or newer)"}},
		Enable: func(s string) string { return javaDisabled.ReplaceAllString(s, "") },
		Frame:  []string{keepSignatures, "Standard library only: do not add dependencies or edit build.gradle."},
		Build:  []string{"build", ".gradle"},
	},
}

// languageKeys lists every language in name order.
func languageKeys() []string {
	keys := make([]string, 0, len(languages))
	for k := range languages {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// parseLanguages reads --lang: one key, a comma list, or "all".
func parseLanguages(s string) ([]*language, error) {
	keys := strings.Split(s, ",")
	if strings.TrimSpace(s) == "all" {
		keys = languageKeys()
	}
	var out []*language
	seen := map[string]bool{}
	for _, k := range keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		l := languages[k]
		if l == nil {
			return nil, fmt.Errorf("unknown language %q; choose from %s, or all", k, strings.Join(languageKeys(), ", "))
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, errors.New("--lang names no language")
	}
	return out, nil
}

// testLine is the verdict as a shell line, for the prompt.
func (l *language) testLine() string {
	parts := make([]string, len(l.Test))
	for i, argv := range l.Test {
		parts[i] = strings.Join(argv, " ")
	}
	return strings.Join(parts, " && ")
}

// preflight checks a language's toolchain and returns the versions found. It
// runs before the first exercise, so a missing tool stops the run instead of
// scoring every exercise as a wrong answer.
func (l *language) preflight(nodeModules string) (string, error) {
	var versions []string
	for _, n := range l.Needs {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		out, err := exec.CommandContext(ctx, n.Cmd[0], n.Cmd[1:]...).CombinedOutput()
		cancel()
		if err != nil {
			return "", fmt.Errorf("%s needs %q to work: %s", l.Name, strings.Join(n.Cmd, " "), n.Hint)
		}
		versions = append(versions, strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]))
	}
	if l.NodeModules {
		if _, err := os.Stat(filepath.Join(nodeModules, ".bin", "jest")); err != nil {
			return "", fmt.Errorf("%s needs the exercises' test packages in %q (--node-modules): copy any exercise's package.json into its parent directory and install the packages there", l.Name, nodeModules)
		}
	}
	return strings.Join(versions, "; "), nil
}

// testsPass is the verdict: every test command exits 0 in work, all of them
// within timeout. The output is kept beside the workdir's files.
func (l *language) testsPass(work string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var log strings.Builder
	defer func() { writeFileBestEffort(filepath.Join(work, l.Key+"-test.out"), []byte(log.String())) }()
	for _, argv := range l.Test {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), l.Env...)
		// The test binary is a grandchild. Killing only the build tool would
		// leave an endless loop running, and this call waiting on its output.
		killTree(cmd)
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.CombinedOutput()
		fmt.Fprintf(&log, "$ %s\n%s\n", strings.Join(argv, " "), out)
		if ctx.Err() != nil {
			fmt.Fprintf(&log, "timed out after %s\n", timeout)
		}
		if err != nil {
			return false
		}
	}
	return true
}

// clean removes what the toolchain built. The agent's own files stay.
func (l *language) clean(work string) {
	for _, d := range l.Build {
		_ = os.RemoveAll(filepath.Join(work, d))
	}
	if l.NodeModules {
		_ = os.Remove(filepath.Join(work, "node_modules")) // the link, not its target
	}
}
