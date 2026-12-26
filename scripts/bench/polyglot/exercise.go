package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// exercise.go owns everything about one Exercism polyglot exercise as it
// exists in the pinned checkout: what it declares about itself, how a
// pristine working copy of it is built, and what the agent is told to do.
//
// The one rule that must never be relaxed: `.meta/` holds the reference
// SOLUTION, and `.approaches/` and `.articles/` hold worked ones. Every
// dot-directory is excluded from the working copy. Leaking one would make the
// benchmark measure copying, not coding.
const (
	metaDir = ".meta"
	docsDir = ".docs"
)

// Exercise is one practice exercise resolved from the pinned checkout.
type Exercise struct {
	Lang *language
	// Name is the directory name ("alphametics") and the row's exercise key.
	Name string
	// Dir is the exercise's source directory inside the pinned checkout.
	Dir string
	// Solution are the stub files the agent is expected to implement,
	// relative to the exercise root (from .meta/config.json files.solution).
	Solution []string
	// Test are the test files the agent must not modify.
	Test []string
	// Reference is the reference solution, inside .meta/. Only --self-check
	// reads it.
	Reference []string
}

// ID names the exercise across languages. Go keeps its bare name, so its rows
// still line up with runs recorded before the other languages existed.
func (e Exercise) ID() string {
	if e.Lang == nil || e.Lang.Key == "go" {
		return e.Name
	}
	return e.Lang.Key + "/" + e.Name
}

// metaConfig is the subset of .meta/config.json this runner reads.
type metaConfig struct {
	Files struct {
		Solution []string `json:"solution"`
		Test     []string `json:"test"`
		Example  []string `json:"example"`
	} `json:"files"`
}

// DiscoverExercises lists one language's practice exercises in the pinned
// checkout, sorted by name so `--only N` selects a stable prefix across runs.
func DiscoverExercises(srcRoot string, lang *language) ([]Exercise, error) {
	practice := filepath.Join(srcRoot, lang.Key, "exercises", "practice")
	entries, err := os.ReadDir(practice)
	if err != nil {
		return nil, fmt.Errorf("failed to read practice dir %s: %w", practice, err)
	}
	var out []Exercise
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		ex, err := loadExercise(filepath.Join(practice, e.Name()))
		if err != nil {
			return nil, err
		}
		ex.Lang = lang
		out = append(out, ex)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func loadExercise(dir string) (Exercise, error) {
	ex := Exercise{Name: filepath.Base(dir), Dir: dir}
	b, err := os.ReadFile(filepath.Join(dir, metaDir, "config.json"))
	if err != nil {
		return ex, fmt.Errorf("failed to read %s config: %w", ex.Name, err)
	}
	var mc metaConfig
	if err := json.Unmarshal(b, &mc); err != nil {
		return ex, fmt.Errorf("failed to parse %s config: %w", ex.Name, err)
	}
	ex.Solution = mc.Files.Solution
	ex.Test = mc.Files.Test
	ex.Reference = mc.Files.Example
	if len(ex.Solution) == 0 {
		return ex, fmt.Errorf("exercise %s declares no solution files", ex.Name)
	}
	return ex, nil
}

// SelectExercises applies --exercise (explicit names, in the order given) and
// --only N (the first N of each language). An explicit selection wins; the two
// are not combined. A bare name selects that exercise in every chosen language;
// "rust/wordy" selects one.
func SelectExercises(byLang [][]Exercise, names []string, only int) ([]Exercise, error) {
	var out []Exercise
	if len(names) > 0 {
		for _, n := range names {
			found := false
			for _, exs := range byLang {
				for _, e := range exs {
					if n == e.Name || (e.Lang != nil && n == e.Lang.Key+"/"+e.Name) {
						out, found = append(out, e), true
					}
				}
			}
			if !found {
				return nil, fmt.Errorf("unknown exercise %q (run with --list to see what is available)", n)
			}
		}
		return out, nil
	}
	for _, exs := range byLang {
		if only > 0 && only < len(exs) {
			exs = exs[:only]
		}
		out = append(out, exs...)
	}
	return out, nil
}

// PrepareWorkdir materialises a pristine working copy of the exercise at dest:
// every file the exercism template ships EXCEPT its dot-directories (see
// metaDir), with every test switched on. It returns the sha256 of each declared
// solution file so a later comparison can tell whether the agent actually
// changed anything on disk.
func PrepareWorkdir(ex Exercise, dest, nodeModules string) (map[string]string, error) {
	if err := stageFiles(ex, dest, func(string) bool { return true }); err != nil {
		return nil, err
	}
	if ex.Lang.NodeModules {
		if err := os.Symlink(nodeModules, filepath.Join(dest, "node_modules")); err != nil {
			return nil, fmt.Errorf("failed to link node_modules for %s: %w", ex.Name, err)
		}
	}
	return HashSolutionFiles(ex, dest)
}

// RestoreFiles puts back every template file that isn't a solution file — the
// tests, their helpers, the build files — so the verdict always comes from the
// corpus's own tests. It returns how many test files the agent had changed.
func RestoreFiles(ex Exercise, dest string) (int, error) {
	changed := 0
	for _, rel := range ex.Test {
		want, err := stagedContent(ex, rel)
		if err != nil {
			return 0, err
		}
		if got, err := os.ReadFile(filepath.Join(dest, rel)); err != nil || !bytes.Equal(got, want) {
			changed++
		}
	}
	return changed, stageFiles(ex, dest, func(rel string) bool { return !slices.Contains(ex.Solution, filepath.ToSlash(rel)) })
}

// stagedContent is a template file as the working copy should hold it.
func stagedContent(ex Exercise, rel string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(ex.Dir, rel))
	if err != nil {
		return nil, fmt.Errorf("failed to read %s of %s: %w", rel, ex.Name, err)
	}
	if ex.Lang.Enable != nil && slices.Contains(ex.Test, filepath.ToSlash(rel)) {
		b = []byte(ex.Lang.Enable(string(b)))
	}
	return b, nil
}

// stageFiles copies the template files that keep approves into dest.
func stageFiles(ex Exercise, dest string, keep func(rel string) bool) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("failed to create workdir %s: %w", dest, err)
	}
	err := filepath.WalkDir(ex.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(ex.Dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dest, rel), 0o755)
		}
		if !d.Type().IsRegular() || !keep(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := stagedContent(ex, rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(dest, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
	if err != nil {
		return fmt.Errorf("failed to stage %s: %w", ex.Name, err)
	}
	return nil
}

// HashSolutionFiles digests every declared solution file under root. A file
// that does not exist hashes to "" — a deleted stub still counts as a change.
func HashSolutionFiles(ex Exercise, root string) (map[string]string, error) {
	out := make(map[string]string, len(ex.Solution))
	for _, rel := range ex.Solution {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			if os.IsNotExist(err) {
				out[rel] = ""
				continue
			}
			return nil, fmt.Errorf("failed to hash %s: %w", rel, err)
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

// CountChanged reports how many solution files differ between two digests.
func CountChanged(before, after map[string]string) int {
	n := 0
	for rel, b := range before {
		if after[rel] != b {
			n++
		}
	}
	return n
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

// FreePass reports whether the exercise passes before anyone touches it.
func (e Exercise) FreePass() bool {
	return e.Lang != nil && slices.Contains(e.Lang.FreePasses, e.Name)
}

// sourceFiles are the solution files to write code in. Rust exercises also
// declare Cargo.toml, which the task frame asks to leave alone.
func (e Exercise) sourceFiles() []string {
	return slices.DeleteFunc(slices.Clone(e.Solution), func(f string) bool { return f == "Cargo.toml" })
}

// BuildPrompt assembles the single turn the agent is given: the exercise's
// own instructions verbatim, then the task frame (which files to implement,
// which not to touch, how correctness is checked).
//
// The frame deliberately states constraints, not a procedure — a recipe
// ("first read X, then write Y") would measure the recipe rather than the
// agent (see CLAUDE.md's note on non-prescriptive prompts).
func BuildPrompt(ex Exercise) (string, error) {
	var b strings.Builder
	main := filepath.Join(ex.Dir, docsDir, "instructions.md")
	body, err := os.ReadFile(main)
	if err != nil {
		return "", fmt.Errorf("failed to read instructions for %s: %w", ex.Name, err)
	}
	b.Write(body)
	if extra, err := os.ReadFile(filepath.Join(ex.Dir, docsDir, "instructions.append.md")); err == nil {
		b.WriteString("\n\n")
		b.Write(extra)
	}
	b.WriteString("\n\n# Task\n\n")
	if ex.Lang.Key == "go" {
		b.WriteString("Implement the exercise above in this Go module so its existing tests pass.\n\n")
	} else {
		fmt.Fprintf(&b, "Implement the exercise above in this %s project so its existing tests pass.\n\n", ex.Lang.Name)
	}
	fmt.Fprintf(&b, "- Implement: %s\n", strings.Join(ex.sourceFiles(), ", "))
	if len(ex.Test) > 0 {
		fmt.Fprintf(&b, "- Do not modify the test files: %s\n", strings.Join(ex.Test, ", "))
	}
	for _, f := range ex.Lang.Frame {
		fmt.Fprintf(&b, "- %s\n", f)
	}
	fmt.Fprintf(&b, "- Correctness is decided by `%s` in this directory.\n", ex.Lang.testLine())
	return b.String(), nil
}
