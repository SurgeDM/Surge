package clipboard

import (
	"net/url"
	"strings"
)

// ExtractURL returns the normalized HTTP(S) URL or an empty string for invalid input.
func ExtractURL(text string) string {
	text = strings.TrimSpace(text)

	// Quick reject: too long, contains newlines, or obviously not a URL
	if len(text) > 2048 || strings.ContainsAny(text, "\n\r") {
		return ""
	}

	parsed, err := url.Parse(text)
	// url.Parse lower-cases the scheme, so HTTPS:// is accepted too.
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}

	return parsed.String()
}

func ReadURL() string {
	text, err := Read()
	if err != nil {
		return ""
	}
	return ExtractURL(text)
}
