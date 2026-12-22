package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/syedshariq-a/harness/agent"
	"github.com/syedshariq-a/harness/tool"
	"github.com/syedshariq-a/harness/tool/builtin"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, dir string) map[string]tool.Tool {
	t.Helper()
	files, err := builtin.OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	tools := map[string]tool.Tool{}
	for _, tl := range files.Tools() {
		tools[tl.Spec().Name] = tl
	}
	return tools
}

func call(t *testing.T, tl tool.Tool, in map[string]any) (string, error) {
	t.Helper()
	input, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tl.Call(t.Context(), input)
	return res.Content, err
}

func TestRootEscape(t *testing.T) {
	const secret = "TOP-SECRET"
	base := t.TempDir()
	root := filepath.Join(base, "root")
	write(t, base, map[string]string{
		"outside/secret.txt": secret,
		"root/in/plain.txt":  "harmless",
	})
	outside := filepath.Join(base, "outside")
	link(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "file-abs"))
	link(t, "../outside/secret.txt", filepath.Join(root, "file-rel"))
	link(t, outside, filepath.Join(root, "dir-abs"))
	link(t, "../../outside", filepath.Join(root, "in", "dir-rel"))
	link(t, "in", filepath.Join(root, "dir-inside"))
	link(t, "in/plain.txt", filepath.Join(root, "file-inside"))
	tools := open(t, root)

	for _, p := range []string{
		"..", "../outside", "../outside/secret.txt", "in/../../outside/secret.txt",
		outside, filepath.Join(outside, "secret.txt"), root,
		"file-abs", "file-rel", "dir-abs", "dir-abs/secret.txt", "in/dir-rel", "in/dir-rel/secret.txt",
	} {
		for name, tl := range tools {
			in := map[string]any{"path": p}
			if name == "grep" {
				in["pattern"] = "."
			}
			got, err := call(t, tl, in)
			if err == nil {
				t.Errorf("%s %s: no error, got %q", name, p, got)
			}
			if strings.Contains(got+fmt.Sprint(err), secret) {
				t.Errorf("%s %s: leaked the file", name, p)
			}
		}
	}
	if got, err := call(t, tools["grep"], map[string]any{"pattern": "."}); err != nil || got != "in/plain.txt:1: harmless\n" {
		t.Errorf("grep over the root gives %q, %v", got, err)
	}

	// Links that stay inside work.
	for _, p := range []string{"file-inside", "dir-inside/plain.txt", "./in//plain.txt", "in/../in/plain.txt"} {
		if got, err := call(t, tools["read_file"], map[string]any{"path": p}); err != nil || got != "1\tharmless\n" {
			t.Errorf("read_file %s gives %q, %v", p, got, err)
		}
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("é", 700)
	write(t, dir, map[string]string{
		"three":  "a\r\n\nc",
		"ended":  "a\nb\n",
		"empty":  "",
		"binary": "a\x00b",
		"long":   long + "\nnext",
		"sub/x":  "",
	})
	read := open(t, dir)["read_file"]
	for _, tc := range []struct {
		in   map[string]any
		want string
		err  string
	}{
		{map[string]any{"path": "three"}, "1\ta\n2\t\n3\tc\n", ""},
		{map[string]any{"path": "ended"}, "1\ta\n2\tb\n", ""},
		{map[string]any{"path": "three", "offset": 2, "limit": 1}, "2\t\n[more lines follow, continue at offset 3]", ""},
		{map[string]any{"path": "three", "offset": 3, "limit": 1}, "3\tc\n", ""},
		{map[string]any{"path": "three", "offset": 4}, "", "the file has 3 lines"},
		{map[string]any{"path": "three", "limit": -1}, "", "negative"},
		{map[string]any{"path": "empty"}, "[the file is empty]", ""},
		{map[string]any{"path": "long"}, "1\t" + strings.Repeat("é", 500) + " [400 more bytes in this line]\n2\tnext\n", ""},
		{map[string]any{"path": "binary"}, "", "binary"},
		{map[string]any{"path": "sub"}, "", "is a directory"},
		{map[string]any{"path": "nope"}, "", "nope"},
		{map[string]any{}, "", "path is required"},
	} {
		got, err := call(t, read, tc.in)
		if got != tc.want || (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%v: got %q, %v", tc.in, got, err)
		}
	}
}

// Following the offsets has to give every line, and each page has to fit the
// output cap of a run, or the cap would cut off the offset.
func TestReadFilePages(t *testing.T) {
	const lines = 5000
	var content strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&content, "line %d %s\n", i, strings.Repeat("x", i%90))
	}
	dir := t.TempDir()
	write(t, dir, map[string]string{"big": content.String()})
	read := open(t, dir)["read_file"]

	var got strings.Builder
	next := regexp.MustCompile(`\[more lines follow, continue at offset (\d+)\]$`)
	pages := 0
	for offset := "1"; offset != ""; {
		pages++
		res, err := read.Call(t.Context(), json.RawMessage(`{"path":"big","offset":`+offset+`}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) > agent.DefaultOutputCap {
			t.Fatalf("page of %d bytes is over the cap", len(res.Content))
		}
		page := res.Content
		offset = ""
		if m := next.FindStringSubmatch(page); m != nil {
			offset = m[1]
			page = strings.TrimSuffix(page, m[0])
		}
		for line := range strings.Lines(page) {
			_, text, _ := strings.Cut(line, "\t")
			got.WriteString(text)
		}
	}
	if pages < 2 || got.String() != content.String() {
		t.Errorf("%d pages give %d bytes, want %d", pages, got.Len(), content.Len())
	}
}

func TestListDir(t *testing.T) {
	dir := t.TempDir()
	many := map[string]string{"b.txt": "", "a/x": "", ".hidden": ""}
	for i := range 2000 {
		many[fmt.Sprintf("many/%s-%04d", strings.Repeat("n", 20), i)] = ""
	}
	write(t, dir, many)
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	list := open(t, dir)["list_dir"]
	for p, want := range map[string]string{
		"":      ".hidden\na/\nb.txt\nempty/\nmany/\n",
		".":     ".hidden\na/\nb.txt\nempty/\nmany/\n",
		"a/":    "x\n",
		"empty": "[the directory is empty]",
	} {
		if got, err := call(t, list, map[string]any{"path": p}); err != nil || got != want {
			t.Errorf("%q: got %q, %v", p, got, err)
		}
	}
	if _, err := call(t, list, map[string]any{"path": "b.txt"}); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("got error %v", err)
	}
	got, err := call(t, list, map[string]any{"path": "many"})
	if err != nil || len(got) > agent.DefaultOutputCap || !strings.HasSuffix(got, " more entries]") {
		t.Errorf("got %d bytes, %v", len(got), err)
	}
}

func TestGrep(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"a.go":        "package a\nfunc Foo() {}\n",
		"sub/b.go":    "// Foo is here\r\n",
		".git/config": "Foo",
		"image":       "Foo\x00",
		"minified":    strings.Repeat("é", 3000) + "Bar",
		"many":        strings.Repeat("match me\n", 10000),
	})
	grep := open(t, dir)["grep"]
	for in, want := range map[[2]string]string{
		{"Foo", ""}:              "a.go:2: func Foo() {}\nsub/b.go:1: // Foo is here\n",
		{"Foo", "sub"}:           "sub/b.go:1: // Foo is here\n",
		{"^func", "a.go"}:        "a.go:2: func Foo() {}\n",
		{"here$", "sub/b.go"}:    "sub/b.go:1: // Foo is here\n",
		{"nothing like it", "."}: "[no matches]\n",
		{"Bar", "minified"}:      "minified:1: " + strings.Repeat("é", 500) + " [5003 more bytes in this line]\n",
	} {
		if got, err := call(t, grep, map[string]any{"pattern": in[0], "path": in[1]}); err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for pattern, p := range map[string]string{"(": "", "Foo": "image", "x": "nope"} {
		if got, err := call(t, grep, map[string]any{"pattern": pattern, "path": p}); err == nil {
			t.Errorf("%s in %q: got %q", pattern, p, got)
		}
	}
	got, err := call(t, grep, map[string]any{"pattern": "match"})
	if err != nil || len(got) > agent.DefaultOutputCap || !utf8.ValidString(got) || !strings.Contains(got, "more matches follow") {
		t.Errorf("got %d bytes, %v", len(got), err)
	}
}

func TestFileToolsStopWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"a": "text"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tools := open(t, dir)
	for name, in := range map[string]string{"read_file": `{"path":"a"}`, "grep": `{"pattern":"x"}`} {
		if _, err := tools[name].Call(ctx, json.RawMessage(in)); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: got error %v", name, err)
		}
	}
}

func TestFileToolsAreSafe(t *testing.T) {
	for name, tl := range open(t, t.TempDir()) {
		if spec := tl.Spec(); spec.Concurrency != tool.Safe || spec.Timeout <= 0 {
			t.Errorf("%s: %+v", name, spec)
		}
	}
}

func TestOpenFilesNeedsADirectory(t *testing.T) {
	if _, err := builtin.OpenFiles(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Error("opened a directory that does not exist")
	}
}

// Invalid bytes grow when the run replaces them, which must not push a page
// over the output cap.
func TestGarbledFilesStayBelowTheCap(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"garbled": strings.Repeat(strings.Repeat("a\xff", 40)+"\n", 2000)})
	tools := open(t, dir)
	for name, in := range map[string]map[string]any{
		"read_file": {"path": "garbled"},
		"grep":      {"pattern": "a"},
	} {
		got, err := call(t, tools[name], in)
		if err != nil || !utf8.ValidString(got) || len(got) > agent.DefaultOutputCap || !strings.Contains(got, "follow, ") {
			t.Errorf("%s: %d bytes, valid %v, %v", name, len(got), utf8.ValidString(got), err)
		}
	}
}
