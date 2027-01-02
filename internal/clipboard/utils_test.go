package clipboard

import (
	"maps"
	"testing"
)

func TestParseCurl(t *testing.T) {
	tests := []struct {
		name    string
		cmd     string
		url     string
		headers map[string]string
	}{
		{
			name: "multiline with headers after URL",
			cmd: `curl 'https://i.ytimg.com/an_webp/8gaSCj1-6ck/mqdefault_6s.webp?du=3000' \
  -H 'sec-ch-ua-platform: "Linux"' \
  -H 'Referer: https://www.youtube.com/'`,
			url: "https://i.ytimg.com/an_webp/8gaSCj1-6ck/mqdefault_6s.webp?du=3000",
			headers: map[string]string{
				"sec-ch-ua-platform": `"Linux"`,
				"Referer":            "https://www.youtube.com/",
			},
		},
		{
			name:    "header before URL",
			cmd:     `curl -H 'Referer: https://wrong.com' 'https://correct.com'`,
			url:     "https://correct.com",
			headers: map[string]string{"Referer": "https://wrong.com"},
		},
		{
			name: "apostrophe in double-quoted URL",
			cmd:  `curl "https://example.org/it's.zip"`,
			url:  "https://example.org/it's.zip",
		},
		{
			name:    "escaped quotes in double-quoted header",
			cmd:     `curl --header "sec-ch-ua: \"Sample\";v=\"123\"" https://example.org/file.zip`,
			url:     "https://example.org/file.zip",
			headers: map[string]string{"sec-ch-ua": `"Sample";v="123"`},
		},
		{
			name: "stop at a shell terminator after the URL",
			cmd:  `curl 'https://example.org/file.zip'; curl 'https://other.example/' -H 'X-Other: ignored'`,
			url:  "https://example.org/file.zip",
		},
		{
			name:    "keep separators inside quotes",
			cmd:     `curl "https://example.org/a;b?x=1&y=2" -H 'X-Note: one;two'&& echo done`,
			url:     "https://example.org/a;b?x=1&y=2",
			headers: map[string]string{"X-Note": "one;two"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, headers := ParseCurl(tt.cmd)
			if url != tt.url {
				t.Errorf("URL = %q, want %q", url, tt.url)
			}
			if !maps.Equal(headers, tt.headers) {
				t.Errorf("headers = %q, want %q", headers, tt.headers)
			}
		})
	}
}
