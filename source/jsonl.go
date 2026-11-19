package source

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
)

// JSONLReader reads bounded newline-delimited records without buffering a file.
type JSONLReader struct {
	r         *bufio.Reader
	line      int
	bytesRead int64
}

func NewJSONLReader(r io.Reader) *JSONLReader { return &JSONLReader{r: bufio.NewReaderSize(r, 64<<10)} }

// Continue after the specified number of physical lines, including blank lines.
func (r *JSONLReader) SetPreviousLines(n int) { r.line = n }
func (r *JSONLReader) LinesRead() int         { return r.line }

// BytesRead includes the original line endings, including CRLF and blank lines.
func (r *JSONLReader) BytesRead() int64 { return r.bytesRead }

// Next returns the exact record bytes (excluding the line terminator). Oversized
// records are drained and reported without exposing their contents.
func (r *JSONLReader) Next() ([]byte, int, error) {
	return r.NextContext(context.Background())
}

// NextContext also observes cancellation while draining an oversized record.
func (r *JSONLReader) NextContext(ctx context.Context) ([]byte, int, error) {
	return r.next(ctx, false)
}

// NextCompleteContext withholds an unterminated final record from append-only readers.
func (r *JSONLReader) NextCompleteContext(ctx context.Context) ([]byte, int, error) {
	return r.next(ctx, true)
}

func (r *JSONLReader) next(ctx context.Context, completeOnly bool) ([]byte, int, error) {
	r.line++
	var b []byte
	tooLarge := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, r.line, err
		}
		frag, err := r.r.ReadSlice('\n')
		r.bytesRead += int64(len(frag))
		if len(b)+len(frag) > MaxRecordBytes+1 {
			tooLarge = true
		} else if !tooLarge {
			b = append(b, frag...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return nil, r.line, err
		}
		if err == io.EOF && (completeOnly || (len(frag) == 0 && len(b) == 0)) {
			r.line--
			return nil, r.line, io.EOF
		}
		if tooLarge {
			return nil, r.line, fmt.Errorf("record exceeds %d bytes", MaxRecordBytes)
		}
		b = bytes.TrimSuffix(b, []byte{'\n'})
		b = bytes.TrimSuffix(b, []byte{'\r'})
		if len(b) > MaxRecordBytes {
			return nil, r.line, fmt.Errorf("record exceeds %d bytes", MaxRecordBytes)
		}
		return b, r.line, nil
	}
}
