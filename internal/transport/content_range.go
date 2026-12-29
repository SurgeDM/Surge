package transport

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/SurgeDM/Surge/internal/types"
)

// ValidateContentRange checks a single 206 response against the inclusive range
// sent on the wire. The response must give a numeric total even when the caller
// knows the size. A zero expected size lets a probe discover that total.
func ValidateContentRange(resp *http.Response, start, end, expectedSize int64) (int64, error) {
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return 0, fmt.Errorf("%w: expected one Content-Range header, got %d", types.ErrInvalidRange, len(values))
	}
	unit, spec, _ := strings.Cut(values[0], " ")
	first, rest, _ := strings.Cut(spec, "-")
	last, size, _ := strings.Cut(rest, "/")
	// Parse unsigned decimal fields within the signed file offset limit.
	from, errFrom := strconv.ParseUint(first, 10, 63)
	to, errTo := strconv.ParseUint(last, 10, 63)
	total, errTotal := strconv.ParseUint(size, 10, 63)
	if !strings.EqualFold(unit, "bytes") || errFrom != nil || errTo != nil || errTotal != nil || from > to || to >= total {
		return 0, fmt.Errorf("%w: invalid Content-Range header %.128q", types.ErrInvalidRange, values[0])
	}
	if int64(from) != start || int64(to) != end {
		return 0, fmt.Errorf("%w: got bytes %d-%d, requested %d-%d", types.ErrInvalidRange, from, to, start, end)
	}
	if expectedSize > 0 && int64(total) != expectedSize {
		return 0, fmt.Errorf("%w: Content-Range total %d, expected %d", types.ErrInvalidRange, total, expectedSize)
	}
	if err := ValidateRangeBody(resp, end-start+1); err != nil {
		return 0, err
	}
	return int64(total), nil
}

// ValidateRangeBody checks the representation before a worker writes a 206 or
// a whole-file 200. Chunked transfers have no declared length to compare.
func ValidateRangeBody(resp *http.Response, expectedLength int64) error {
	if resp.ContentLength >= 0 && resp.ContentLength != expectedLength {
		return fmt.Errorf("%w: Content-Length %d, expected %d", types.ErrInvalidRange, resp.ContentLength, expectedLength)
	}
	encodings := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(encodings) > 1 || (len(encodings) == 1 && !strings.EqualFold(encodings[0], "identity")) {
		return fmt.Errorf("%w: expected identity encoding, got %q", types.ErrInvalidRange, encodings)
	}
	return nil
}
