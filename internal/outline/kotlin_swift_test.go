package outline

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestOutlineKotlinSwiftNames: the regex tier names Kotlin and Swift
// declarations, including modifier-prefixed ones, and the extensions map to
// their language keys.
func TestOutlineKotlinSwiftNames(t *testing.T) {
	cases := []struct {
		name string
		file string
		body string
		want []string
		lang string
	}{
		{
			name: "kotlin",
			file: "Shapes.kt",
			body: "package shapes\n\n" +
				"private fun helper() {}\n" +
				"data class Point(val x: Int)\n" +
				"sealed interface Shape\n" +
				"enum class Color { RED }\n" +
				"object Registry\n" +
				"suspend fun load() {}\n" +
				"override fun toString() = \"\"\n",
			want: []string{
				"private fun helper",
				"data class Point",
				"sealed interface Shape",
				"enum class Color",
				"object Registry",
				"suspend fun load",
				"override fun toString",
			},
			lang: "kt",
		},
		{
			name: "kotlin script",
			file: "build.kts",
			body: "fun a() {}\nfun b() {}\n",
			want: []string{"fun a", "fun b"},
			lang: "kt",
		},
		{
			name: "swift",
			file: "Shapes.swift",
			body: "import Foundation\n\n" +
				"public struct Point {}\n" +
				"final class Box {}\n" +
				"protocol Drawable {}\n" +
				"enum Kind { case a }\n" +
				"extension Point {}\n" +
				"private func helper() {}\n" +
				"static func make() {}\n" +
				"func run() {}\n",
			want: []string{
				"public struct Point",
				"final class Box",
				"protocol Drawable",
				"enum Kind",
				"extension Point",
				"private func helper",
				"static func make",
				"func run",
			},
			lang: "swift",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fileLang(tc.file); got != tc.lang {
				t.Fatalf("fileLang(%q) = %q, want %q", tc.file, got, tc.lang)
			}
			p := filepath.Join(t.TempDir(), tc.file)
			// listUnits skips files at or under smallFileLines, so pad past it
			// with comment lines that no declaration pattern matches.
			writeFile(t, p, tc.body+strings.Repeat("// padding\n", smallFileLines))
			entries, err := Outline(p, 4000)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != len(tc.want) {
				t.Fatalf("got %d entries, want %d: %+v", len(entries), len(tc.want), entries)
			}
			for i, w := range tc.want {
				if !strings.HasPrefix(entries[i].Name, w) {
					t.Errorf("entry %d name = %q, want prefix %q", i, entries[i].Name, w)
				}
			}
		})
	}
}
