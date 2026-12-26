package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// selfcheck.go tests the benchmark itself, with no model: every exercise's
// reference solution must pass its tests, and the untouched stub must fail
// them. A reference that fails means a toolchain or staging problem would be
// scored as the model's mistake; a stub that passes means the tests aren't
// really running.

// useReference overwrites the staged solution files with the reference ones.
func useReference(ex Exercise, work string) error {
	// Some Rust references use crates the stub's Cargo.toml doesn't list.
	if manifest := filepath.Join(ex.Dir, metaDir, "Cargo-example.toml"); fileExists(manifest) {
		if err := copyFile(manifest, filepath.Join(work, "Cargo.toml")); err != nil {
			return err
		}
	}
	used := map[string]bool{}
	for _, ref := range ex.Reference {
		dst := ""
		for _, match := range []func(sol string) bool{
			func(sol string) bool { return filepath.Base(sol) == filepath.Base(ref) },
			func(sol string) bool { return filepath.Ext(sol) == filepath.Ext(ref) },
		} {
			for _, sol := range ex.Solution {
				if dst == "" && !used[sol] && match(sol) {
					dst = sol
				}
			}
		}
		if dst == "" {
			// A file the reference adds beside the solution.
			if len(ex.Solution) == 0 {
				return fmt.Errorf("no place for reference file %s", ref)
			}
			dst = filepath.Join(filepath.Dir(ex.Solution[0]), filepath.Base(ref))
		}
		used[dst] = true
		if err := copyFile(filepath.Join(ex.Dir, ref), filepath.Join(work, dst)); err != nil {
			return err
		}
	}
	return nil
}

// checkExercise returns "" when the exercise scores as it should.
func checkExercise(o *options, ex Exercise, root string) string {
	try := func(kind string, prepare func(work string) error) (bool, string) {
		work := filepath.Join(root, kind, ex.Lang.Key, ex.Name)
		if _, err := PrepareWorkdir(ex, work, o.nodeModules); err != nil {
			return false, err.Error()
		}
		if err := prepare(work); err != nil {
			return false, err.Error()
		}
		pass := ex.Lang.testsPass(work, o.testTimeout)
		if kind == "stub" || pass {
			_ = os.RemoveAll(work)
		} else {
			ex.Lang.clean(work)
		}
		return pass, ""
	}
	if pass, fault := try("reference", func(w string) error { return useReference(ex, w) }); fault != "" {
		return fault
	} else if !pass {
		return "the reference solution fails its own tests"
	}
	if pass, fault := try("stub", func(string) error { return nil }); fault != "" {
		return fault
	} else if free := ex.FreePass(); pass && !free {
		return "the untouched stub passes; if that is how the exercise ships, add it to FreePasses"
	} else if !pass && free {
		return "listed in FreePasses, but the untouched stub fails"
	}
	return ""
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// selfCheck checks every selected exercise and reports the ones that don't
// score as they should.
func selfCheck(o *options, selected []Exercise) error {
	root, err := os.MkdirTemp("", "polyglot-selfcheck-")
	if err != nil {
		return fmt.Errorf("failed to create a work dir: %w", err)
	}
	problems := make([]string, len(selected))
	slots := make(chan struct{}, max(1, runtime.NumCPU()/3))
	var wg sync.WaitGroup
	for i, ex := range selected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			problems[i] = checkExercise(o, ex, root)
		}()
	}
	wg.Wait()

	bad := 0
	totals, good := map[string]int{}, map[string]int{}
	for i, ex := range selected {
		totals[ex.Lang.Key]++
		if problems[i] == "" {
			good[ex.Lang.Key]++
			continue
		}
		bad++
		fmt.Printf("  %-34s %s\n", ex.ID(), problems[i])
	}
	for _, k := range languageKeys() {
		if totals[k] > 0 {
			fmt.Printf("%-12s %d/%d exercises score as they should\n", k, good[k], totals[k])
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d exercise(s) don't; test output is under %s", bad, strings.TrimSuffix(root, "/"))
	}
	return os.RemoveAll(root)
}
