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
				"fun toString() = \"\"\n",
			want: []string{
				"private fun helper",
				"data class Point",
				"sealed interface Shape",
				"enum class Color",
				"object Registry",
				"suspend fun load",
				"fun toString",
			},
			lang: "kt",
		},
		{
			name: "kotlin class with indented members",
			file: "UserRepo.kt",
			body: "package repo\n\n" +
				"class UserRepo(private val db: Db) {\n" +
				"    fun find(id: Int): User? = null\n" +
				"    override suspend fun load() {\n" +
				"    }\n" +
				"    private fun helper() {}\n" +
				"}\n",
			want: []string{
				"class UserRepo",
				"fun find",
				"override suspend fun load",
				"private fun helper",
			},
			lang: "kt",
		},
		{
			name: "kotlin annotated and value declarations",
			file: "Compose.kt",
			body: "@Composable fun Greeting() {}\n" +
				"value class Meters(val v: Double)\n" +
				"class Holder {\n" +
				"    @Composable fun Badge() {}\n" +
				"}\n",
			want: []string{
				"@Composable fun Greeting",
				"value class Meters",
				"class Holder",
				"@Composable fun Badge",
			},
			lang: "kt",
		},
		{
			name: "swift class with indented members",
			file: "UserRepo.swift",
			body: "import Foundation\n\n" +
				"class UserRepo {\n" +
				"    init(db: Db) {}\n" +
				"    func find(id: Int) -> User? { nil }\n" +
				"    @objc func load() {}\n" +
				"    private func helper() {}\n" +
				"}\n",
			want: []string{
				"class UserRepo",
				"init(",
				"func find",
				"@objc func load",
				"private func helper",
			},
			lang: "swift",
		},
		{
			name: "swift annotated class",
			file: "Store.swift",
			body: "@MainActor class Store {}\n" +
				"final class Cache {}\n",
			want: []string{
				"@MainActor class Store",
				"final class Cache",
			},
			lang: "swift",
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
