package utils

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/h2non/filetype"
)

const MaxFilenameLength = 240

// DetermineFilename extracts the filename from a URL and HTTP response,
// applying various heuristics. It returns the determined filename,
// a new io.Reader that includes any sniffed header bytes, and an error.
func DetermineFilename(rawurl string, resp *http.Response) (string, io.Reader, error) {
	parsed, err := url.Parse(rawurl)
	if err != nil {
		return "", nil, err
	}

	// Changing flow to determine candidate filename first

	var candidate string

	// 1. Content-Disposition
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		var name string
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			name = params["filename"]
		} else {
			name = lenientDispositionFilename(cd)
		}
		if name != "" {
			candidate = name
			Debug("Filename from Content-Disposition: %s", candidate)
		}
	}

	// 2. Query Parameters (if no Content-Disposition)
	if candidate == "" {
		q := parsed.Query()
		if name := queryParam(q, "filename"); name != "" {
			candidate = name
			Debug("Filename from query param 'filename': %s", candidate)
		} else if name := queryParam(q, "file"); name != "" {
			candidate = name
			Debug("Filename from query param 'file': %s", candidate)
		}
	}

	// 3. URL Path
	if candidate == "" {
		candidate = filepath.Base(parsed.Path)
		Debug("Filename from URL path: %s", candidate)
	}

	filename := sanitizeFilename(candidate)
	if sanitizedBecameExtensionOnly(candidate, filename) {
		filename = ""
	}

	header := make([]byte, 512)
	n, rerr := io.ReadFull(resp.Body, header)
	if rerr != nil {
		if rerr == io.ErrUnexpectedEOF || rerr == io.EOF {
			header = header[:n]
		} else {
			return "", nil, fmt.Errorf("reading header: %w", rerr)
		}
	} else {
		header = header[:n]
	}

	body := io.MultiReader(bytes.NewReader(header), resp.Body)

	kind, _ := filetype.Match(header)

	if IsLoggingEnabled() {
		mimeType := http.DetectContentType(header)
		Debug("Detected MIME: %s", mimeType)

		if kind != filetype.Unknown {
			Debug("Magic Type: %s %s", kind.Extension, kind.MIME)
		}
	}

	if candidate == "." && len(header) >= 4 && bytes.HasPrefix(header, []byte{0x50, 0x4B, 0x03, 0x04}) && len(header) >= 30 {
		nameLen := int(binary.LittleEndian.Uint16(header[26:28]))
		start := 30
		end := start + nameLen
		if end <= len(header) {
			zipName := string(header[start:end])
			if zipName != "" {
				filename = sanitizeFilename(zipName)
				Debug("ZIP internal filename: %q", zipName)
			}
		}
	}

	if filepath.Ext(filename) == "" {
		if kind != filetype.Unknown && kind.Extension != "" {
			filename = filename + "." + kind.Extension
			Debug("Added extension from magic type: %s", kind.Extension)
		}
	}

	if sanitizedBecameExtensionOnly(candidate, filename) {
		filename = ""
	}

	if filename == "" || filename == "." || filename == "/" || filename == "_" {
		filename = "download.bin"
		Debug("Falling back to default filename: download.bin")
	}

	Debug("Final resolved filename: %s", filename)

	return filename, body, nil
}

// lenientDispositionFilename recovers the filename from a Content-Disposition
// header that mime.ParseMediaType rejects outright, such as an unquoted value
// with spaces (filename=my report.pdf), which browsers, curl and wget accept.
// A decodable UTF-8 filename* wins over filename, as it does in the strict path.
func lenientDispositionFilename(cd string) string {
	var plain string
	for _, part := range splitDispositionParams(cd) {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "filename*":
			fields := strings.SplitN(unquoteDispositionValue(value), "'", 3)
			if len(fields) != 3 || !strings.EqualFold(fields[0], "utf-8") {
				continue
			}
			if name, err := url.PathUnescape(fields[2]); err == nil && name != "" && utf8.ValidString(name) {
				return name
			}
		case "filename":
			if plain == "" {
				plain = unquoteDispositionValue(value)
			}
		}
	}
	return plain
}

// splitDispositionParams splits on semicolons that are outside quoted strings.
// A quote opens a quoted string only as the first character of a value, so a
// bare quote inside an unquoted value cannot swallow the parameters after it.
// Whitespace before the value is whatever strings.TrimSpace removes, because
// that is how the caller trims the value.
func splitDispositionParams(cd string) []string {
	var parts []string
	start, quoted, sawEquals, valueStart := 0, false, false, false
	for i := 0; i < len(cd); i++ {
		c := cd[i]
		if quoted {
			switch c {
			case '\\':
				if i+1 < len(cd) && (cd[i+1] == '"' || cd[i+1] == '\\') {
					i++
				}
			case '"':
				quoted = false
			}
			continue
		}
		switch c {
		case ';':
			parts = append(parts, cd[start:i])
			start, sawEquals, valueStart = i+1, false, false
		case '=':
			valueStart = !sawEquals
			sawEquals = true
		case '"':
			quoted, valueStart = valueStart, false
		default:
			r, size := utf8.DecodeRuneInString(cd[i:])
			i += size - 1
			if !unicode.IsSpace(r) {
				valueStart = false
			}
		}
	}
	return append(parts, cd[start:])
}

func unquoteDispositionValue(value string) string {
	if !strings.HasPrefix(value, `"`) {
		return value
	}
	var b strings.Builder
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			// Only \" and \\ are escapes; a lone backslash is a Windows path separator.
			if i+1 < len(value) && (value[i+1] == '"' || value[i+1] == '\\') {
				i++
			}
			b.WriteByte(value[i])
		case '"':
			return b.String()
		default:
			b.WriteByte(value[i])
		}
	}
	return b.String()
}

// queryParam returns the first value for key, matching the parameter name
// case-insensitively because servers spell it fileName, FileName and so on.
func queryParam(q url.Values, key string) string {
	if v := q.Get(key); v != "" {
		return v
	}
	for name, values := range q {
		if strings.EqualFold(name, key) && len(values) > 0 && values[0] != "" {
			return values[0]
		}
	}
	return ""
}

func sanitizedBecameExtensionOnly(original, sanitized string) bool {
	sanitizedBase := filepath.Base(strings.TrimSpace(sanitized))
	if sanitizedBase == "" || !strings.HasPrefix(sanitizedBase, ".") || filepath.Ext(sanitizedBase) != sanitizedBase {
		return false
	}

	originalBase := filepath.Base(strings.TrimSpace(original))
	if originalBase == "" || originalBase == "." || originalBase == "/" {
		return true
	}
	return !strings.HasPrefix(originalBase, ".")
}

// TruncateFilename ensures a filename does not exceed MaxFilenameLength
// while preserving the extension and being UTF-8 safe.
func TruncateFilename(name string) string {
	if len(name) <= MaxFilenameLength {
		return name
	}
	ext := filepath.Ext(name)
	extBytes := len(ext)
	maxBase := MaxFilenameLength - extBytes

	if maxBase < 1 {
		// Extension alone is too long - hard-truncate by rune so we don't split mid-char
		b := []byte(name)
		for len(b) > MaxFilenameLength {
			_, size := utf8.DecodeLastRune(b)
			b = b[:len(b)-size]
		}
		return string(b)
	}

	base := strings.TrimSuffix(name, ext)
	b := []byte(base)
	for len(b) > maxBase {
		_, size := utf8.DecodeLastRune(b)
		b = b[:len(b)-size]
	}
	return string(b) + ext
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)

	if name == "." || name == "/" || name == "\\" || name == "" {
		return "_"
	}

	// Remove invalid characters for Windows/Linux/macOS
	for _, ch := range []string{"<", ">", ":", "\"", "|", "?", "*"} {
		name = strings.ReplaceAll(name, ch, "_")
	}

	// Remove unprintable control characters
	var b strings.Builder
	for _, c := range name {
		if (c >= 32 && c < 127) || c > 159 { // Keep printable ASCII and non-control Unicode (skip C1 control chars U+0080–U+009F)
			b.WriteRune(c)
		}
	}
	name = b.String()

	// Trim trailing spaces and periods (both invalid on Windows), after
	// stripping control characters so a control char trailing the periods
	// (e.g. "file.pdf.\x01") doesn't shield them. The TrimRight cutset clears
	// interleaved trailing dots and spaces in one pass (e.g. "file. ." and the
	// space re-exposed by removing a trailing period); TrimSpace also clears
	// any leading whitespace.
	name = strings.TrimSpace(name)
	name = strings.TrimRight(name, ". ")

	if name == "" {
		return "_"
	}

	if len(name) > MaxFilenameLength {
		name = TruncateFilename(name)
		Debug("Truncated extremely long filename to %d bytes", MaxFilenameLength)
	}

	return name
}
