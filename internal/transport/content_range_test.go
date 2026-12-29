package transport

import (
	"errors"
	"net/http"
	"testing"

	"github.com/SurgeDM/Surge/internal/types"
)

func TestValidateContentRange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ranges   []string
		length   int64
		encoding string
		valid    bool
	}{
		{"exact", []string{"bytes 4-7/10"}, 4, "", true},
		{"chunked", []string{"Bytes 4-7/10"}, -1, "identity", true},
		{"missing", nil, 4, "", false},
		{"duplicate", []string{"bytes 4-7/10", "bytes 4-7/10"}, 4, "", false},
		{"wrong start", []string{"bytes 3-7/10"}, -1, "", false},
		{"wrong end", []string{"bytes 4-8/10"}, -1, "", false},
		{"wrong total", []string{"bytes 4-7/11"}, 4, "", false},
		{"unknown total", []string{"bytes 4-7/*"}, 4, "", false},
		{"overflow", []string{"bytes 4-7/9223372036854775808"}, 4, "", false},
		{"signed", []string{"bytes +4-7/10"}, 4, "", false},
		{"wrong unit", []string{"items 4-7/10"}, 4, "", false},
		{"multiple", []string{"bytes 4-7/10, bytes 4-7/10"}, 4, "", false},
		{"wrong length", []string{"bytes 4-7/10"}, 3, "", false},
		{"compressed", []string{"bytes 4-7/10"}, 4, "gzip", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: make(http.Header), ContentLength: tc.length}
			for _, value := range tc.ranges {
				resp.Header.Add("Content-Range", value)
			}
			if tc.encoding != "" {
				resp.Header.Set("Content-Encoding", tc.encoding)
			}
			size, err := ValidateContentRange(resp, 4, 7, 10)
			if tc.valid {
				if err != nil || size != 10 {
					t.Fatalf("got size=%d err=%v, want size=10", size, err)
				}
			} else if !errors.Is(err, types.ErrInvalidRange) {
				t.Fatalf("expected invalid range error, got %v", err)
			}
		})
	}
}
