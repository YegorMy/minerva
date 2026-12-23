package sqlite

import (
	"strconv"
	"strings"

	"github.com/YegorMy/minerva/model"
)

// Bind an offset to this reader's ordered, visible result. Imports and hidden
// edits outside the result leave it usable. No snapshot survives the request.
func areaPage(reader string, query, rows any, cursor string, total int) (int, string, error) {
	sum, err := schemeDigest("area_page_v1", []any{reader, query, rows})
	if err != nil {
		return 0, "", err
	}
	prefix := sum[:24] + "."
	if cursor == "" {
		return 0, prefix, nil
	}
	tail, ok := strings.CutPrefix(cursor, prefix)
	offset, err := strconv.Atoi(tail)
	if !ok || err != nil || offset < 1 || offset >= total {
		return 0, "", model.ErrAreaCursor
	}
	return offset, prefix, nil
}

func areaContinuation(prefix string, end, total int) string {
	if end >= total {
		return ""
	}
	return prefix + strconv.Itoa(end)
}
