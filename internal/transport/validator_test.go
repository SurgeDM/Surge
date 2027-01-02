package transport

import (
	"net/http"
	"testing"
)

func TestIfRangeSelection(t *testing.T) {
	const modified = "Mon, 01 Jun 2020 00:00:00 GMT"
	const date = "Mon, 01 Jun 2020 00:01:00 GMT"
	for _, tc := range []struct{ tag, when, want string }{
		{`"v1"`, date, `"v1"`}, {`W/"v1"`, date, ""}, {"unquoted", date, ""}, {`"a", "b"`, date, ""},
		{"", date, modified}, {"", modified, ""}, {"", "Mon, 01 Jun 2020 00:00:59 GMT", ""}, {"", "bad", ""},
	} {
		h := make(http.Header)
		h.Set("Date", tc.when)
		h.Set("Last-Modified", modified)
		if tc.tag != "" {
			h.Set("ETag", tc.tag)
		}
		if got := HTTPValidator(h).IfRange; got != tc.want {
			t.Errorf("tag=%q date=%q: got %q want %q", tc.tag, tc.when, got, tc.want)
		}
	}
	resp := &http.Response{StatusCode: 206, Header: make(http.Header)}
	if err := CheckIfRange(resp, modified); err != nil {
		t.Fatalf("omitted validator: %v", err)
	}
	resp.Header.Set("Last-Modified", date)
	if CheckIfRange(resp, modified) == nil {
		t.Fatal("accepted changed date")
	}
}
