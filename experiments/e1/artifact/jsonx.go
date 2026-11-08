// Package artifact defines the on-disk formats shared by experiment E1 (Minerva memory
// format experiment): the export (e1-export/1), the run descriptor (e1-run/1), the
// extraction journal (e1-extraction-journal/2), records (e1-records/2), the price table
// (e1-price-table/1) and the shared budget ledger (e1-budget-ledger/1), plus ID and hash
// helpers. Readers are strict: exactly one JSON value, no duplicate keys, no unknown or
// case-variant keys, all fields present. Wire bytes are encoding/json output with HTML
// escaping disabled and no trailing LF.
package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"

	"aluna/minerva/runner"
)

// MaxJSONDepth bounds nesting for every strict reader.
const MaxJSONDepth = 32

// ErrFormat is wrapped by every reader error about malformed or non-conforming artifacts.
var ErrFormat = errors.New("e1 artifact: invalid format")

func formatErr(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrFormat}, a...)...)
}

// Marshal encodes v as compact JSON without HTML escaping and without a trailing LF.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// SHA256Hex is the lowercase hex sha256 of b.
func SHA256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// HashArray is the full sha256 over the compact UTF-8 JSON array of items (no LF). Every
// composite ID is built this way, never by delimiter concatenation. The encoding is exactly
// Marshal's: Go always escapes U+2028 and U+2029 as \u2028/\u2029 (and invalid UTF-8 as
// U+FFFD), so independent implementations must do the same.
func HashArray(items ...any) (string, error) {
	b, err := Marshal(items)
	if err != nil {
		return "", err
	}
	return SHA256Hex(b), nil
}

// DecodeStrict decodes exactly one JSON value into v (a pointer to a struct). It rejects
// duplicate keys, invalid UTF-8, trailing data, unknown fields, case-variant keys and
// missing fields: the decoded structure of the input must equal that of the re-encoding of
// the decoded value, so every struct field must be present with its exact name. Whitespace
// and key order are NOT significant; the stored bytes are what hashes commit to.
// Fields tagged omitempty are optional.
func DecodeStrict(b []byte, v any) error {
	if err := decodeKnown(b, v); err != nil {
		return err
	}
	out, err := Marshal(v)
	if err != nil {
		return formatErr("cannot re-encode")
	}
	var a, c any
	if decodeNumbers(b, &a) != nil || decodeNumbers(out, &c) != nil || !reflect.DeepEqual(a, c) {
		return formatErr("fields missing, misspelled or not in canonical form")
	}
	return nil
}

// DecodeKnown is DecodeStrict without the required-field/canonical-form check (used for
// hand-written files such as the price table). Unknown fields are still rejected.
func DecodeKnown(b []byte, v any) error { return decodeKnown(b, v) }

func decodeKnown(b []byte, v any) error {
	if err := runner.ValidateStrictJSON(b, MaxJSONDepth); err != nil {
		return formatErr("not strict JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return formatErr("cannot decode (unknown field or wrong type)")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return formatErr("trailing data")
	}
	return nil
}

func decodeNumbers(b []byte, v *any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

// SplitLines splits JSONL content. Every line must end with LF; a final fragment without LF
// is returned separately as torn. Empty lines are an error.
func SplitLines(b []byte) (lines [][]byte, torn []byte, err error) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return lines, b, nil
		}
		if i == 0 {
			return nil, nil, formatErr("empty JSONL line")
		}
		lines = append(lines, b[:i])
		b = b[i+1:]
	}
	return lines, nil, nil
}

// JSONLine returns Marshal(v) followed by LF.
func JSONLine(v any) ([]byte, error) {
	b, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// DecodeJSONL strictly decodes every line of b with the given constructor-less callback.
// A torn tail is an error here; use SplitLines directly where it can be repaired.
func DecodeJSONL(b []byte, each func(line []byte) error) error {
	lines, torn, err := SplitLines(b)
	if err != nil {
		return err
	}
	if len(torn) > 0 {
		return formatErr("torn last line")
	}
	for _, l := range lines {
		if err := each(l); err != nil {
			return err
		}
	}
	return nil
}

// SafeRel validates a relative path stored in an artifact: non-empty, slash-separated,
// clean, not absolute, no "." or ".." elements.
func SafeRel(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return formatErr("unsafe path")
	}
	for _, e := range strings.Split(p, "/") {
		if e == "" || e == "." || e == ".." {
			return formatErr("unsafe path")
		}
	}
	return nil
}

// ReadFileLimited reads a regular file of at most max bytes. A symlink as the final path
// component is refused (lstat plus O_NOFOLLOW); the limit is enforced on the opened
// descriptor, not on a prior stat. For files inside a run or export directory use ReadInside,
// which also refuses symlinked parent components.
func ReadFileLimited(path string, max int64) ([]byte, error) {
	if st, err := os.Lstat(path); err != nil {
		return nil, err
	} else if st.Mode()&os.ModeSymlink != 0 {
		return nil, formatErr("symlinked file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, max)
}

// ErrTooLarge is returned (wrapping ErrFormat) when a file exceeds its byte limit. The size
// is checked on the opened descriptor before anything is read; a file that grows while being
// read is cut off after max+1 bytes.
var ErrTooLarge = fmt.Errorf("%w: file too large", ErrFormat)

func readLimited(f *os.File, max int64) ([]byte, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, formatErr("not a regular file")
	}
	if st.Size() > max {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrTooLarge, max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrTooLarge, max)
	}
	return b, nil
}

// ReadInside reads root/rel (rel validated by SafeRel) refusing any symlink on the way: every
// component below root is lstat'ed, and the final open uses O_NOFOLLOW. The size limit is
// enforced on the opened descriptor.
func ReadInside(root, rel string, max int64) ([]byte, error) {
	if err := SafeRel(rel); err != nil {
		return nil, err
	}
	cur := root
	for _, el := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, el)
		st, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, formatErr("symlink inside an artifact directory")
		}
	}
	f, err := os.OpenFile(cur, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, max)
}

// Private modes for experiment artifacts.
const (
	DirMode  = 0o700
	FileMode = 0o600
)

// WriteFileSync writes data to path (created exclusively, mode 0600, directories 0700), fsyncs
// the file and its directory. It refuses to overwrite.
func WriteFileSync(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), DirMode); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, FileMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// SyncDir fsyncs a directory.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
