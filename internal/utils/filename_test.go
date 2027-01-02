package utils

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		// Basic cases
		{"simple filename", "file.zip", "file.zip"},
		{"filename with spaces", "  file.zip  ", "file.zip"},
		{"filename with backslash", "path\\file.zip", "file.zip"},
		{"filename with forward slash", "path/file.zip", "file.zip"},
		{"filename with colon", "file:name.zip", "file_name.zip"},
		{"filename with asterisk", "file*name.zip", "file_name.zip"},
		{"filename with question mark", "file?name.zip", "file_name.zip"},
		{"filename with quotes", "file\"name.zip", "file_name.zip"},
		{"filename with angle brackets", "file<name>.zip", "file_name_.zip"},
		{"filename with pipe", "file|name.zip", "file_name.zip"},
		{"dot only", ".", "_"},
		{"multiple bad chars", "b*c?d.zip", "b_c_d.zip"},

		// Extended test cases
		{"unicode filename", "文件.zip", "文件.zip"}, // Now kept as-is, not stripped!
		{"emoji in filename", "file🎉.zip", "file🎉.zip"},
		{"filename with extension only", ".gitignore", ".gitignore"}, // keep dot
		{"filename with multiple dots", "file.tar.gz", "file.tar.gz"},
		{"filename with hyphen", "my-file.zip", "my-file.zip"},
		{"filename with underscore", "my_file.zip", "my_file.zip"}, // Previously replaced with hyphens, now kept
		{"mixed case", "MyFile.ZIP", "MyFile.ZIP"},                 // No longer lowercased
		{"all spaces becomes empty after trim", "   ", "_"},
		{"tabs and newlines", "\tfile\n.zip", "file.zip"},
		{"very long extension", "file.verylongextension", "file.verylongextension"},
		{"numbers in name", "file123.zip", "file123.zip"},
		{"consecutive bad chars", "file***name.zip", "file___name.zip"},

		// Security test cases
		{"ansi escape codes", "\x1b[31mred.zip", "[31mred.zip"},
		{"control chars", "file\x07name.zip", "filename.zip"},
		{"extremely long filename", strings.Repeat("a", 300) + ".zip", strings.Repeat("a", 236) + ".zip"},
		{"long unicode filename", strings.Repeat("文件", 150) + ".zip", strings.Repeat("文件", 39) + ".zip"},
		{"mid-length unicode filename", strings.Repeat("中", 100) + ".zip", strings.Repeat("中", 78) + ".zip"},
		{"unicode filename over limit", strings.Repeat("中", 250) + ".zip", strings.Repeat("中", 78) + ".zip"},
		{"unicode filename with long extension", strings.Repeat("中", 10) + "." + strings.Repeat("a", 250), strings.Repeat("中", 10) + "." + strings.Repeat("a", 209)},
		{"trailing period shielded by control char", "file.pdf.\x01", "file.pdf"},
		{"multiple trailing periods shielded by control char", "report..\x02", "report"},
		{"trailing space after period", "file . ", "file"},
		{"trailing period after space", "doc .", "doc"},
		{"interleaved trailing periods and spaces", "file. .", "file"},
		{"space-shielded period with control char", "file.txt .\x01", "file.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeFilename(tt.input)
			if got != tt.expected {
				t.Errorf("sanitizeFilename(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestDetermineFilename_PriorityOrder(t *testing.T) {
	// Helper to create a minimal ZIP header
	makeZipHeader := func(internalName string) []byte {
		h := make([]byte, 30+len(internalName))
		copy(h[0:4], []byte{0x50, 0x4B, 0x03, 0x04}) // Signature
		h[26] = byte(len(internalName))              // Filename length
		copy(h[30:], internalName)                   // Filename
		return h
	}

	zipContent := makeZipHeader("internal_id_123.txt")
	pdfContent := []byte("%PDF-1.4\n") // Magic bytes for PDF

	tests := []struct {
		name     string
		url      string
		headers  http.Header
		body     []byte
		expected string
	}{
		{
			name: "Priority 1: Content-Disposition beats all",
			url:  "https://example.com/file?filename=wrong.txt",
			headers: http.Header{
				"Content-Disposition": []string{`attachment; filename="correct.zip"`},
			},
			body:     zipContent,
			expected: "correct.zip",
		},
		{
			name:     "Priority 2: Query Param beats URL Path",
			url:      "https://example.com/download.php?filename=report.pdf",
			headers:  http.Header{},
			body:     pdfContent,
			expected: "report.pdf",
		},
		{
			name:     "Priority 2: Query Param name is case-insensitive",
			url:      "https://example.com/download.do?id=1&fileName=report.pdf",
			headers:  http.Header{},
			body:     pdfContent,
			expected: "report.pdf",
		},
		{
			name:     "Priority 3: URL Path beats ZIP Header",
			url:      "https://example.com/logs_january.zip",
			headers:  http.Header{},
			body:     zipContent,
			expected: "logs_january.zip", // sanitize no longer replaces underscore
		},
		{
			name:     "Priority 4: ZIP Header used when URL is generic",
			url:      "", // Generic path
			headers:  http.Header{},
			body:     zipContent,
			expected: "internal_id_123.txt",
		},
		{
			name:     "ZIP Header name is sanitized",
			url:      "https://example.com",
			headers:  http.Header{},
			body:     makeZipHeader("dir\\\x1b]0;title\x07re:port\x1b[31m.txt"),
			expected: "]0;titlere_port[31m.txt",
		},
		{
			name:     "ZIP Header name with only control characters is replaced",
			url:      "https://example.com",
			headers:  http.Header{},
			body:     makeZipHeader("\x1b\x07"),
			expected: "_.zip",
		},
		{
			name:     "Priority 5: MIME sniffing adds extension to generic name",
			url:      "https://example.com/get-file",
			headers:  http.Header{},
			body:     pdfContent,
			expected: "get-file.pdf",
		},
		{
			name:     "Fallback: Default name when everything is missing",
			url:      "",
			headers:  http.Header{},
			body:     []byte("random data"),
			expected: "download.bin",
		},
		{
			name:     "Fallback: Extension-only sanitized output from unicode name",
			url:      "https://example.com/download?filename=文件.zip",
			headers:  http.Header{},
			body:     []byte("random data"),
			expected: "文件.zip", // unicode is no longer ignored
		},
		{
			name:     "Fallback: MIME inference should not recreate hidden extension-only filename",
			url:      "https://example.com/download?filename=文件",
			headers:  http.Header{},
			body:     pdfContent,
			expected: "文件.pdf", // unicode is kept, and mime added
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Header: tt.headers,
				Body:   io.NopCloser(bytes.NewReader(tt.body)),
			}

			filename, _, err := DetermineFilename(tt.url, resp)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			if filename != tt.expected {
				t.Errorf("got %q, want %q", filename, tt.expected)
			}
		})
	}
}

func TestDetermineFilename_ContentDispositionExtraParams(t *testing.T) {
	// Regression: the server-supplied Content-Disposition filename must win even
	// when the header carries extra RFC 6266 parameters (creation-date, size, ...).
	pdfContent := []byte("%PDF-1.4\n")

	tests := []struct {
		name     string
		url      string
		headers  http.Header
		expected string
	}{
		{
			name: "filename kept with creation-date param",
			url:  "https://example.com/download?filename=wrong.txt",
			headers: http.Header{
				"Content-Disposition": []string{`attachment; filename="report.pdf"; creation-date="Wed, 12 Feb 1997 16:29:51 -0500"`},
			},
			expected: "report.pdf",
		},
		{
			name: "filename kept with size param",
			url:  "https://example.com/download?filename=wrong.txt",
			headers: http.Header{
				"Content-Disposition": []string{`attachment; filename="archive.zip"; size=12345`},
			},
			expected: "archive.zip",
		},
		{
			name: "filename* with RFC 5987 encoding is decoded and prioritized",
			url:  "https://example.com/download",
			headers: http.Header{
				"Content-Disposition": []string{`attachment; filename="fallback.pdf"; filename*=UTF-8''report%20Q1.pdf`},
			},
			expected: "report Q1.pdf",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Header: tt.headers,
				Body:   io.NopCloser(bytes.NewReader(pdfContent)),
			}

			filename, _, err := DetermineFilename(tt.url, resp)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			if filename != tt.expected {
				t.Errorf("got %q, want %q", filename, tt.expected)
			}
		})
	}
}

func TestDetermineFilename_LoggingIntegration(t *testing.T) {
	// Setup temp dir for logs
	tempDir, err := os.MkdirTemp("", "surge-debug-integration")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	// Enable logging
	ConfigureDebug(tempDir)
	defer ConfigureDebug("")

	resp := &http.Response{
		Header: http.Header{},
		Body:   io.NopCloser(bytes.NewReader([]byte("%PDF-1.4\n"))),
	}

	filename, _, err := DetermineFilename("https://example.com/test", resp)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if filename != "test.pdf" {
		t.Errorf("got %q, want test.pdf", filename)
	}
}

func TestDetermineFilename_ContentDispositionRejectedByStrictParser(t *testing.T) {
	// Servers send these forms and browsers, curl and wget accept them, but
	// mime.ParseMediaType rejects the whole header.
	tests := []struct {
		name        string
		disposition string
		expected    string
	}{
		{"unquoted value with spaces", `attachment; filename=my report.pdf`, "my report.pdf"},
		{"unquoted value with spaces and a later param", `attachment; filename=my report.pdf; size=12345`, "my report.pdf"},
		{"missing closing quote", `attachment; filename="broken.pdf`, "broken.pdf"},
		{"missing disposition type", `filename="untyped.pdf"`, "untyped.pdf"},
		{"quoted value containing a semicolon", `attachment; filename="a;b.pdf"; x=y z`, "a;b.pdf"},
		{"escaped quote in quoted value", `attachment; filename="say \"hi\".pdf"; x=y z`, "say _hi_.pdf"},
		{"filename* preferred over unquoted filename", `attachment; filename=plain name.pdf; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf`, "résumé.pdf"},
		{"filename* with a language tag", `attachment; filename=plain name.pdf; filename*=utf-8'en'annual%20report.pdf`, "annual report.pdf"},
		{"quoted filename* is unquoted before decoding", `attachment; filename=plain.pdf; filename*="UTF-8''r%C3%A9sum%C3%A9.pdf"; x=y z`, "résumé.pdf"},
		{"Windows path in an unterminated quoted value", `attachment; filename="C:\docs\my report.pdf`, "my report.pdf"},
		{"Windows path in a quoted value", `attachment; filename="C:\docs\my report.pdf"; x=y z`, "my report.pdf"},
		{"escaped backslash in a quoted value", `attachment; filename="C:\\docs\\my report.pdf"; x=y z`, "my report.pdf"},
		{"bare quote inside an unquoted value does not hide filename*", `attachment; filename=my"report.pdf; filename*=UTF-8''better.pdf`, "better.pdf"},
		{"bare quote inside an unquoted value", `attachment; filename=my"report 1.pdf; size=3`, "my_report 1.pdf"},
		{"non-breaking space before a quoted value", "attachment; filename=\u00a0\"report;Q1.pdf\"; x=y z", "report;Q1.pdf"},
		{"line break before a quoted value", "attachment; filename=\r\n \"report;Q1.pdf\"; x=y z", "report;Q1.pdf"},
		{"undecodable filename* falls back to filename", `attachment; filename=plain name.pdf; filename*=UTF-8''bad%ZZ.pdf`, "plain name.pdf"},
		{"path in unquoted value is stripped", `attachment; filename=../../etc/my passwd.pdf`, "my passwd.pdf"},
		{"no filename at all falls back to the URL", `attachment; size=1 2`, "fallback.pdf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Header: http.Header{"Content-Disposition": []string{tt.disposition}},
				Body:   io.NopCloser(bytes.NewReader([]byte("%PDF-1.4\n"))),
			}

			filename, _, err := DetermineFilename("https://example.com/fallback.pdf", resp)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			if filename != tt.expected {
				t.Errorf("got %q, want %q", filename, tt.expected)
			}
		})
	}
}

func TestSplitDispositionParamsIsLinear(t *testing.T) {
	// Each bare quote used to rescan the parameter from its start.
	cd := "attachment; x=y z; filename==" + strings.Repeat(`a="`, 1_000_000)
	start := time.Now()
	if got := lenientDispositionFilename(cd); !strings.HasPrefix(got, `=a="a="`) {
		t.Errorf("got a filename starting %q", got[:min(len(got), 12)])
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("parsing a %d byte header took %v", len(cd), elapsed)
	}
}
