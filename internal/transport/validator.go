package transport

import (
	"net/http"
	"time"

	"github.com/SurgeDM/Surge/internal/types"
)

// HTTPValidator selects a strong If-Range value (RFC 9110 sections 8.8 and
// 13.1.5). A date is only eligible in the absence of an entity tag.
func HTTPValidator(h http.Header) types.HTTPValidator {
	v := types.HTTPValidator{ETag: h.Get("ETag"), LastModified: h.Get("Last-Modified")}
	if tags := h.Values("ETag"); len(tags) > 0 {
		if len(tags) == 1 && strongETag(v.ETag) {
			v.IfRange = v.ETag
		}
		return v
	}
	modified, err := http.ParseTime(v.LastModified)
	date, dateErr := http.ParseTime(h.Get("Date"))
	// Allow a conservative margin for clock skew.
	if err == nil && dateErr == nil && len(h.Values("Last-Modified")) == 1 && len(h.Values("Date")) == 1 && date.Sub(modified) >= time.Minute {
		v.IfRange = modified.UTC().Format(http.TimeFormat)
	}
	return v
}

func strongETag(tag string) bool {
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for i := 1; i < len(tag)-1; i++ {
		if c := tag[i]; c < 0x21 || c == '"' || c == 0x7f {
			return false
		}
	}
	return true
}

// CheckIfRange accepts omission of representation headers on a conditional
// 206, but a full response or an explicit contradiction invalidates the pin.
func CheckIfRange(resp *http.Response, pin string) error {
	if pin == "" {
		return nil
	}
	if resp.StatusCode == http.StatusOK {
		return types.ErrFileIdentityChanged
	}
	if resp.StatusCode != http.StatusPartialContent {
		return nil
	}
	key := "Last-Modified"
	if pin[0] == '"' {
		key = "ETag"
	}
	values := resp.Header.Values(key)
	if len(values) == 0 {
		return nil
	}
	if len(values) == 1 {
		value := values[0]
		if key == "Last-Modified" {
			if date, err := http.ParseTime(value); err == nil {
				value = date.UTC().Format(http.TimeFormat)
			}
		}
		if value == pin {
			return nil
		}
	}
	return types.ErrFileIdentityChanged
}

// SetIfRange overrides caller-supplied conditions with the source's pin.
func SetIfRange(req *http.Request, pin string) {
	if pin == "" {
		req.Header.Del("If-Range")
		return
	}
	req.Header.Set("If-Range", pin)
}
