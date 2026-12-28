package outline

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestOutlineLanguages runs one sample per declRe language through Outline and
// checks the sections it names, so a change that breaks one pattern fails here
// (issue #267). Go and Markdown have their own tests in outline_test.go.
func TestOutlineLanguages(t *testing.T) {
	cases := []struct {
		lang  string
		files []string // every extension fileLang maps to lang
		pad   string   // a comment line no pattern matches
		body  string
		want  []string // label prefixes, in file order
	}{
		{
			lang: "py", files: []string{"a.py"}, pad: "# pad\n",
			body: "import os\n\ndef load(p):\n    return p\n\nasync def fetch():\n    pass\n\n@cached\nclass Repo:\n    def find(self):\n        pass\n",
			want: []string{"def load", "async def fetch", "@cached", "class Repo"},
		},
		{
			lang: "js", files: []string{"a.js", "a.jsx", "a.mjs", "a.cjs"}, pad: "// pad\n",
			body: "function load() {}\nasync function fetchAll() {}\nclass Repo {\n  find() {}\n}\nconst limit = 3\nexport default Repo\n",
			want: []string{"function load", "async function fetchAll", "class Repo", "const limit", "export default Repo"},
		},
		{
			lang: "ts", files: []string{"a.ts", "a.tsx"}, pad: "// pad\n",
			body: "interface User {\n  id: number\n}\ntype ID = string\nenum Color { Red }\nexport class Repo {}\nfunction load(): void {}\n",
			want: []string{"interface User", "type ID", "enum Color", "export class Repo", "function load"},
		},
		{
			lang: "rs", files: []string{"a.rs"}, pad: "// pad\n",
			body: "use std::fmt;\n\npub struct Repo {}\nenum Color { Red }\ntrait Find {}\nimpl Find for Repo {}\nfn load() {}\nmod inner {}\nmacro_rules! square {\n}\n",
			want: []string{"pub struct Repo", "enum Color", "trait Find", "impl Find", "fn load", "mod inner", "macro_rules! square"},
		},
		{
			lang: "java", files: []string{"A.java"}, pad: "// pad\n",
			body: "package app;\n\npublic class Repo {\n    public User find(int id) {\n        return null;\n    }\n\n    @Override\n    public String toString() { return \"\"; }\n\n    private static int size() { return 0; }\n}\n\ninterface Finder {}\nenum Color { RED }\nabstract class Base {}\nfinal class Leaf {}\nrecord Point(int x) {}\n",
			want: []string{"public class Repo", "public User find", "@Override", "public String toString", "private static int size", "interface Finder", "enum Color", "abstract class Base", "final class Leaf", "record Point"},
		},
		{
			lang: "c", files: []string{"a.c", "a.cc", "a.cpp", "a.cxx", "a.h", "a.hpp", "a.hxx"}, pad: "// pad\n",
			body: "#include <stdio.h>\n\nstatic int add(int a, int b) {\n    return a + b;\n}\n\nint main(void) {\n    return add(1, 2);\n}\n",
			want: []string{"static int add", "int main"},
		},
		{
			lang: "rb", files: []string{"a.rb"}, pad: "# pad\n",
			body: "module App\nend\n\nclass Repo\n  def find\n  end\nend\n\ndef load\nend\n",
			want: []string{"module App", "class Repo", "def load"},
		},
		{
			lang: "php", files: []string{"a.php"}, pad: "// pad\n",
			body: "<?php\n\nfinal class Repo {\n    public function find(int $id) {}\n}\n\ninterface Finder {}\nfunction load() {}\n",
			want: []string{"final class Repo", "public function find", "interface Finder", "function load"},
		},
		{
			lang: "sh", files: []string{"a.sh", "a.bash", "a.zsh"}, pad: "# pad\n",
			body: "set -e\nfunction build {\n  :\n}\ndeploy() {\n  :\n}\n",
			want: []string{"function build", "deploy()"},
		},
		{
			lang: "sql", files: []string{"a.sql"}, pad: "-- pad\n",
			body: "CREATE TABLE users (id int);\nalter table users add name text;\nINSERT INTO users VALUES (1);\ndrop table old;\n",
			want: []string{"CREATE TABLE users", "alter table users", "INSERT INTO users", "drop table old"},
		},
		{
			lang: "tf", files: []string{"a.tf"}, pad: "# pad\n",
			body: "terraform {\n}\nprovider \"aws\" {\n}\nresource \"aws_s3_bucket\" \"logs\" {\n}\nvariable \"region\" {\n}\noutput \"arn\" {\n}\n",
			want: []string{"terraform", "provider \"aws\"", "resource \"aws_s3_bucket\"", "variable \"region\"", "output \"arn\""},
		},
		{
			lang: "toml", files: []string{"a.toml"}, pad: "# pad\n",
			body: "name = \"app\"\n\n[server]\nport = 1\n\n[[user]]\nid = 1\n",
			want: []string{"[server]", "[[user]]"},
		},
		{
			lang: "ini", files: []string{"a.ini", "a.cfg", "a.conf"}, pad: "; pad\n",
			body: "[server]\nport=1\n\n[client]\nretry=2\n",
			want: []string{"[server]", "[client]"},
		},
		{
			lang: "yaml", files: []string{"a.yaml", "a.yml"}, pad: "# pad\n",
			body: "name: app\nservices:\n  web:\n    port: 1\nbuild-args:\n  - x\n",
			want: []string{"name: app", "services:", "build-args:"},
		},
	}

	covered := map[string]bool{"md": true, "kt": true, "swift": true} // outline_test.go, kotlin_swift_test.go
	for _, tc := range cases {
		covered[tc.lang] = true
		for _, file := range tc.files {
			t.Run(file, func(t *testing.T) {
				if got := fileLang(file); got != tc.lang {
					t.Fatalf("fileLang(%q) = %q, want %q", file, got, tc.lang)
				}
				p := filepath.Join(t.TempDir(), file)
				// A file at or under the small-file floor gets no outline.
				writeFile(t, p, tc.body+strings.Repeat(tc.pad, smallFileLines))
				entries, err := Outline(p, 4000)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, e := range entries {
					got = append(got, e.Name)
				}
				if len(got) != len(tc.want) {
					t.Fatalf("got %d sections %q, want %d %q", len(got), got, len(tc.want), tc.want)
				}
				for i, w := range tc.want {
					if !strings.HasPrefix(got[i], w) {
						t.Errorf("section %d = %q, want prefix %q", i, got[i], w)
					}
				}
			})
		}
	}
	for lang := range declRe {
		if !covered[lang] {
			t.Errorf("declRe has %q but no case here covers it", lang)
		}
	}
}
