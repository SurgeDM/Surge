package transport

import (
	"net/http"
	"testing"
)

func TestValidateContentRange(t *testing.T) {
	for _, tc := range []struct {
		value  string
		length int64
		valid  bool
	}{
		{"bytes 2-4/5", 3, true}, {"Bytes 2-4/5", -1, true},
		{"", 3, false}, {"bytes 2-4/*", 3, true}, {"bytes 2-3/*", 2, true}, {"bytes 2-3/5", 2, true}, {"bytes 2-5/*", 4, false}, {"bytes 2-4/6", 3, false},
		{"bytes 1-4/5", 3, false}, {"bytes 2-3/5", 3, false}, {"bytes 2-4/5", 2, false},
		{"items 2-4/5", 3, false}, {"bytes 2-4/5, bytes 2-4/5", 3, false},
		{"bytes +2-4/5", 3, false}, {"bytes 2-4/9223372036854775808", 3, false},
	} {
		resp := &http.Response{Header: make(http.Header), ContentLength: tc.length}
		resp.Header.Set("Content-Range", tc.value)
		size, end, err := ValidateContentRange(resp, 2, 4, 5)
		if (err == nil) != tc.valid || (tc.valid && (size != 5 || (tc.length >= 0 && end != 2+tc.length))) {
			t.Errorf("%q length %d: size=%d err=%v", tc.value, tc.length, size, err)
		}
	}
}
