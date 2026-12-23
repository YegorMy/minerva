package claude

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/YegorMy/minerva/source"
)

func (*Adapter) SessionClass(ctx context.Context, originalPath, _ string) (source.SessionClass, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := filepath.ToSlash(originalPath)
	if strings.Contains("/"+path, "/subagents/") || strings.HasPrefix(filepath.Base(path), "agent-") {
		return source.SubagentSession, nil
	}
	return source.MainSession, nil
}
