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

	// Must start with http:// or https://
	if !strings.HasPrefix(text, "http://") && !strings.HasPrefix(text, "https://") {
		return ""
	}

	parsed, err := url.Parse(text)
	if err != nil || parsed.Host == "" {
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
