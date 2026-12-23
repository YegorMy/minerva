package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/YegorMy/minerva/source"
)

func (*Adapter) SessionClass(ctx context.Context, _, path string) (source.SessionClass, error) {
	if path == "" {
		return source.UnclassifiedSession, nil
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", errors.New("cannot inspect Codex rollout header")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot read Codex rollout header")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) {
		return "", errors.New("Codex rollout changed during header inspection")
	}
	reader := source.NewJSONLReader(io.LimitReader(f, source.MaxRecordBytes+2))
	var header []byte
	for len(header) == 0 {
		header, _, err = reader.NextContext(ctx)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return source.UnclassifiedSession, nil
		}
	}
	var terminator [1]byte
	if _, err = f.ReadAt(terminator[:], reader.BytesRead()-1); err != nil || terminator[0] != '\n' {
		return source.UnclassifiedSession, nil
	}
	var meta struct {
		Type    string                     `json:"type"`
		Payload map[string]json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(header, &meta) != nil || meta.Type != "session_meta" || meta.Payload == nil {
		return source.UnclassifiedSession, nil
	}
	if isSubagent(meta.Payload) {
		return source.SubagentSession, nil
	}
	return source.MainSession, nil
}
