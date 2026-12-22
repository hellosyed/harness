package builtin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/syedshariq-a/harness/tool"
)

const (
	fileTimeout = 30 * time.Second

	// maxOutput keeps a result and the note at its end below the default
	// output cap of a run, which would otherwise cut off the note.
	maxOutput = 28 << 10

	maxLine   = 1000    // bytes shown of one line
	maxSearch = 1 << 20 // bytes of one line that grep looks at
	sniffLen  = 8000    // bytes searched for a NUL, the mark of a binary file
)

// Files offers read-only access to the files below one directory. Nothing
// outside it can be reached, not even through symbolic links.
type Files struct{ root *os.Root }

// OpenFiles opens dir. Close the result once its tools are no longer in use.
func OpenFiles(dir string) (*Files, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Files{root: root}, nil
}

// Close releases the directory.
func (f *Files) Close() error { return f.root.Close() }

// Tools returns read_file, list_dir and grep.
func (f *Files) Tools() []tool.Tool {
	opts := []tool.Option{tool.WithConcurrency(tool.Safe), tool.WithTimeout(fileTimeout)}
	return []tool.Tool{
		tool.New("read_file", "Reads a text file and numbers its lines. Long files come in pages: a note at the end gives the offset of the next one.", f.readFile, opts...),
		tool.New("list_dir", "Lists the entries of a directory. Directories end in a slash.", f.listDir, opts...),
		tool.New("grep", "Searches text files for a regular expression, going through directories recursively. Gives each matching line as path:line: text.", f.grep, opts...),
	}
}

// clean turns a path from the model into one that is relative to the root. The
// root itself refuses to leave the directory; this only explains it better.
func clean(name string) (string, error) {
	name = filepath.ToSlash(name)
	if path.IsAbs(name) || filepath.IsAbs(name) {
		return "", fmt.Errorf("%s is absolute, give a path relative to the root directory", name)
	}
	name = path.Clean(name) // turns "" into "."
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("%s is outside the root directory", name)
	}
	return name, nil
}

var errBinary = errors.New("is a binary file")

// openText opens a regular file that holds text. Other kinds have to be ruled
// out before opening, because opening a named pipe can wait forever.
func (f *Files) openText(name string) (io.ReadCloser, *bufio.Reader, error) {
	info, err := f.root.Stat(name)
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", name)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	file, err := f.root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	r := bufio.NewReaderSize(file, sniffLen)
	head, err := r.Peek(sniffLen)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = file.Close()
		return nil, nil, err
	}
	if bytes.IndexByte(head, 0) >= 0 {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%s %w", name, errBinary)
	}
	return file, r, nil
}

// readLine reads a line of any length but keeps only its first bytes, at most
// limit of them, without the line ending. cut is how many bytes were dropped.
func readLine(r *bufio.Reader, limit int) (line []byte, cut int, err error) {
	var ended bool
	for !ended {
		var piece []byte
		piece, err = r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			err = nil
		} else {
			ended = true
		}
		if ended {
			piece = bytes.TrimSuffix(bytes.TrimSuffix(piece, []byte("\n")), []byte("\r"))
		}
		keep := min(len(piece), limit-len(line))
		line = append(line, piece[:keep]...)
		cut += len(piece) - keep
	}
	if errors.Is(err, io.EOF) && len(line) > 0 {
		err = nil // the last line has no ending
	}
	return line, cut, err
}

// show makes a line readable that readLine may have cut.
func show(line []byte, cut int) string {
	if cut == 0 {
		return string(line)
	}
	for i := 0; i < utf8.UTFMax && len(line) > 0; i++ {
		if r, size := utf8.DecodeLastRune(line); r != utf8.RuneError || size > 1 {
			break
		}
		line = line[:len(line)-1]
		cut++
	}
	return fmt.Sprintf("%s [%d more bytes in this line]", line, cut)
}

// valid replaces invalid UTF-8. The run would do it as well, but it makes text
// longer, so it has to happen before the length is checked.
func valid(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

type readInput struct {
	Path   string `json:"path" desc:"file to read, relative to the root directory"`
	Offset int    `json:"offset,omitempty" desc:"number of the first line to read, 1 by default"`
	Limit  int    `json:"limit,omitempty" desc:"most lines to read, as many as fit by default"`
}

func (f *Files) readFile(ctx context.Context, in readInput) (string, error) {
	if in.Offset < 0 || in.Limit < 0 {
		return "", errors.New("offset and limit must not be negative")
	}
	name, err := clean(in.Path)
	if err != nil {
		return "", err
	}
	file, r, err := f.openText(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()

	first := max(in.Offset, 1)
	var out strings.Builder
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line, cut, err := readLine(r, maxLine)
		if errors.Is(err, io.EOF) {
			switch {
			case n == 1:
				return "[the file is empty]", nil
			case n <= first:
				return "", fmt.Errorf("offset %d is past the end, the file has %d lines", first, n-1)
			}
			return out.String(), nil
		}
		if err != nil {
			return "", err
		}
		if n < first {
			continue
		}
		numbered := valid(fmt.Sprintf("%d\t%s\n", n, show(line, cut)))
		if out.Len()+len(numbered) > maxOutput || (in.Limit > 0 && n-first >= in.Limit) {
			return fmt.Sprintf("%s[more lines follow, continue at offset %d]", out.String(), n), nil
		}
		out.WriteString(numbered)
	}
}

type listInput struct {
	Path string `json:"path,omitempty" desc:"directory to list, relative to the root directory, which is the default"`
}

func (f *Files) listDir(_ context.Context, in listInput) (string, error) {
	name, err := clean(in.Path)
	if err != nil {
		return "", err
	}
	info, err := f.root.Stat(name)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", name)
	}
	entries, err := fs.ReadDir(f.root.FS(), name)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "[the directory is empty]", nil
	}
	var out strings.Builder
	for i, e := range entries {
		line := valid(e.Name()) + "\n"
		if e.IsDir() {
			line = valid(e.Name()) + "/\n"
		}
		if out.Len()+len(line) > maxOutput {
			return fmt.Sprintf("%s[%d more entries]", out.String(), len(entries)-i), nil
		}
		out.WriteString(line)
	}
	return out.String(), nil
}

type grepInput struct {
	Pattern string `json:"pattern" desc:"regular expression in RE2 syntax"`
	Path    string `json:"path,omitempty" desc:"file or directory to search, relative to the root directory, which is the default"`
}

var errOutputFull = errors.New("output is full")

func (f *Files) grep(ctx context.Context, in grepInput) (string, error) {
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		return "", err
	}
	name, err := clean(in.Path)
	if err != nil {
		return "", err
	}
	info, err := f.root.Stat(name)
	if err != nil {
		return "", err
	}

	var (
		out     strings.Builder
		skipped int // files that could not be read
	)
	if info.IsDir() {
		err = fs.WalkDir(f.root.FS(), name, func(p string, d fs.DirEntry, err error) error {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				skipped++
				return nil //nolint:nilerr // one bad entry must not end the search
			case d.IsDir() && d.Name() == ".git":
				return fs.SkipDir
			case !d.Type().IsRegular():
				return nil // links are not followed, which could go in circles
			}
			err = f.grepFile(ctx, re, p, &out)
			if err == nil || errors.Is(err, errOutputFull) || ctx.Err() != nil {
				return err
			}
			if !errors.Is(err, errBinary) {
				skipped++
			}
			return nil
		})
	} else {
		err = f.grepFile(ctx, re, name, &out)
	}
	switch {
	case errors.Is(err, errOutputFull):
		out.WriteString("[more matches follow, search for something narrower]\n")
	case err != nil:
		return "", err
	case out.Len() == 0:
		out.WriteString("[no matches]\n")
	}
	if skipped > 0 {
		fmt.Fprintf(&out, "[%d files or directories could not be read]\n", skipped)
	}
	return out.String(), nil
}

func (f *Files) grepFile(ctx context.Context, re *regexp.Regexp, name string, out *strings.Builder) error {
	file, r, err := f.openText(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, cut, err := readLine(r, maxSearch)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !re.Match(line) {
			continue
		}
		if len(line) > maxLine {
			line, cut = line[:maxLine], cut+len(line)-maxLine
		}
		match := valid(fmt.Sprintf("%s:%d: %s\n", name, n, show(line, cut)))
		if out.Len()+len(match) > maxOutput {
			return errOutputFull
		}
		out.WriteString(match)
	}
}
