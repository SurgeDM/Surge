package transport

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/SurgeDM/Surge/internal/types"
)

// ValidateContentRange checks a single 206 before its body is used. Only
// metadata probes pass zero for expectedSize to discover the total. They get
// ErrUnknownSize when the header is valid but its total is "*".
// Return the complete size and the exclusive end of the returned span,
// which can be shorter than the request (RFC 9110 section 15.3.7).
func ValidateContentRange(resp *http.Response, start, end, expectedSize int64) (int64, int64, error) {
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return 0, 0, types.ErrInvalidContentRange
	}
	unit, rest, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, 0, types.ErrInvalidContentRange
	}
	span, total, _ := strings.Cut(rest, "/")
	first, last, _ := strings.Cut(span, "-")
	a, e1 := strconv.ParseUint(first, 10, 63)
	b, e2 := strconv.ParseUint(last, 10, 63)
	n := uint64(expectedSize)
	unknown := total == "*" && expectedSize == 0
	if unknown {
		n = b + 1
	} else if total != "*" || expectedSize <= 0 {
		var err error
		n, err = strconv.ParseUint(total, 10, 63)
		if err != nil {
			return 0, 0, types.ErrInvalidContentRange
		}
	}
	if e1 != nil || e2 != nil || a > b || b >= n ||
		int64(a) != start || int64(b) > end || (expectedSize != 0 && int64(n) != expectedSize) ||
		(resp.ContentLength >= 0 && resp.ContentLength != int64(b-a+1)) {
		return 0, 0, types.ErrInvalidContentRange
	}
	if unknown {
		return 0, 0, types.ErrUnknownSize
	}
	return int64(n), int64(b) + 1, nil
}
