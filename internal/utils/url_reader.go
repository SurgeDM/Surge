package utils

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

var (
	jsonURLFieldNames = []string{"url", "link", "uri", "download_url"}
	jsonURLListNames  = []string{"urls", "links", "downloads"}
)

// ReadURLsFromFile reads URLs from a text, CSV, or JSON file.
// Text files accept one URL per line or whitespace-separated URLs.
// Lines starting with # are treated as comments, and inline comments
// after whitespace are also supported.
// Empty lines are ignored and duplicate URLs are removed.
// URLs that differ only by a trailing slash are considered duplicates.
func ReadURLsFromFile(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = file.Close() }()

	input := bufio.NewReader(file)
	if bom, err := input.Peek(3); err == nil && bytes.Equal(bom, []byte{0xEF, 0xBB, 0xBF}) {
		_, _ = input.Discard(3)
	}

	var urls []string
	seen := make(map[string]bool)
	addURL := func(url string) {
		url = strings.TrimSpace(url)
		if url == "" {
			return
		}
		normalized := strings.TrimRight(url, "/")
		if normalized == "" {
			normalized = url
		}
		if !seen[normalized] {
			seen[normalized] = true
			urls = append(urls, url)
		}
	}

	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv":
		err = readCSVURLs(input, addURL)
	case ".json":
		err = readJSONURLs(input, addURL)
	default:
		err = readTextURLs(input, addURL)
	}
	if err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no valid URLs found in file")
	}
	return urls, nil
}

func readTextURLs(r io.Reader, addURL func(string)) error {
	scanner := bufio.NewScanner(r)
	// 64KB initial, 1MB max
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := -1
		for i := 0; i < len(line); i++ {
			if line[i] == '#' && i > 0 && (line[i-1] == ' ' || line[i-1] == '\t') {
				idx = i
				break
			}
		}
		if idx > 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		for _, url := range strings.Fields(line) {
			addURL(url)
		}
	}
	return scanner.Err()
}

// BatchFormatError describes an entry that cannot be read reliably. Its text
// gives the position only, never file contents, which may hold credentials.
type BatchFormatError struct{ msg string }

func (e *BatchFormatError) Error() string { return e.msg }

func batchFormatErrorf(format string, args ...any) error {
	return &BatchFormatError{msg: fmt.Sprintf(format, args...)}
}

// readCSVURLs rejects rows it cannot read reliably. Skipping or guessing would
// silently lose a download or fetch the wrong URL.
func readCSVURLs(r io.Reader, addURL func(string)) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	data, skipped := skipCSVPreamble(data)
	lines := bytes.Split(data, []byte("\n"))
	comma, header, conflict := detectCSVFormat(data, lines)
	if conflict > 0 {
		return batchFormatErrorf("CSV line %d: cannot tell which character separates the columns; quote the URLs or add a header row with a url column", conflict+skipped)
	}
	urlColumn := csvURLColumn(header)
	reader := newCSVReader(data, comma)
	if len(header) > 1 {
		// A row under a header may be numbered "#1", so # is not always a comment.
		reader.Comment = 0
	}

	for first := true; ; first = false {
		record, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if parseErr, ok := errors.AsType[*csv.ParseError](err); ok {
				return batchFormatErrorf("CSV line %d is not valid: %v", parseErr.StartLine+skipped, parseErr.Err)
			}
			return fmt.Errorf("failed to parse CSV: %w", err)
		}
		if (first && header != nil) || isBlankCSV(record) {
			continue
		}
		fileLine, _ := reader.FieldPos(0)
		line := fileLine + skipped
		isQuoted := func(i int) bool {
			return isQuotedCSV(reader, lines, i)
		}

		// A quoted "#2" is a value, not a comment.
		hash := strings.HasPrefix(strings.TrimSpace(record[0]), "#") && !isQuoted(0)
		if hash && len(header) <= 1 {
			continue // an indented comment
		}

		switch {
		case len(header) > 1:
			if hash && len(record) == 1 {
				continue
			}
			if urlColumn >= len(record) || strings.TrimSpace(record[urlColumn]) == "" || (hash && !looksLikeURL(record[urlColumn])) {
				return batchFormatErrorf("CSV line %d is missing URL column %d", line, urlColumn+1)
			}
			if len(record) > len(header) && !isBlankCSV(record[len(header):]) {
				return batchFormatErrorf("CSV line %d has more columns than the header; quote values that contain %q", line, comma)
			}
			addURL(record[urlColumn])

		case len(header) == 1:
			url := record[0]
			if extra := record[1:]; !isBlankCSV(extra) {
				if isQuoted(0) || slices.ContainsFunc(extra, hasHTTPScheme) {
					return batchFormatErrorf("CSV line %d has more columns than the header", line)
				}
				// The header has no other column, so the separator belongs to the URL.
				url = strings.Join(record, string(comma))
			}
			addURL(url)

		case len(record) == 1:
			// The first row may be a header such as "File URL".
			if first && !strings.ContainsAny(record[0], ".:/") {
				continue
			}
			for _, url := range strings.Fields(record[0]) {
				addURL(url)
			}

		default:
			found := false
			for i, field := range record {
				if !hasHTTPScheme(field) {
					continue
				}
				// An unquoted URL can itself contain the separator, so the fields
				// up to the next URL may be the rest of it.
				rest := record[i+1:]
				if next := slices.IndexFunc(rest, hasHTTPScheme); next >= 0 {
					rest = rest[:next]
				}
				if !isBlankCSV(rest) && !isQuoted(i) {
					return batchFormatErrorf("CSV line %d: cannot tell where the URL ends; quote it or add a header row with a url column", line)
				}
				addURL(field)
				found = true
			}
			// The first row may be a header without a recognized URL column.
			if !found && (!first || slices.ContainsFunc(record, looksLikeURL)) {
				return batchFormatErrorf("CSV line %d has no URL", line)
			}
		}
	}
}

func newCSVReader(data []byte, comma rune) *csv.Reader {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.Comma = comma
	reader.Comment = '#'
	reader.FieldsPerRecord = -1
	// Trimming would also swallow the tabs around an empty column.
	reader.TrimLeadingSpace = comma != '\t'
	return reader
}

var csvDelimiters = []rune{',', ';', '\t'}

// skipCSVPreamble drops blank and comment lines before the first row and
// reports how many it dropped. A header such as "#,url" is not a comment.
func skipCSVPreamble(data []byte) ([]byte, int) {
	for skipped := 0; ; skipped++ {
		line, rest, more := bytes.Cut(data, []byte("\n"))
		text := bytes.TrimSpace(line)
		// A row of empty columns is blank too, unless a quoted field continues.
		blank := len(bytes.Trim(text, " \t,;\"")) == 0 && bytes.Count(text, []byte{'"'})%2 == 0
		if !more || (!blank && (text[0] != '#' || csvHeader(line) != nil)) {
			return data, skipped
		}
		data = rest
	}
}

// csvHeader returns the columns of a header row that names a URL column.
func csvHeader(line []byte) []string {
	for _, comma := range csvDelimiters {
		if header := readCSVHeader(line, comma); header != nil {
			return header
		}
	}
	return nil
}

func readCSVHeader(data []byte, comma rune) []string {
	reader := newCSVReader(data, comma)
	reader.Comment = 0
	record, err := reader.Read()
	if err != nil || csvURLColumn(record) < 0 {
		return nil
	}
	return record
}

// detectCSVFormat picks the delimiter and returns the header row, if any.
// Without a header it uses the first row where a delimiter clearly separates a
// URL from another column, because a plain URL may contain a delimiter itself.
// If two delimiters fit that row, it returns the row's line as a conflict.
func detectCSVFormat(data []byte, lines [][]byte) (comma rune, header []string, conflict int) {
	for _, comma := range csvDelimiters {
		if header := readCSVHeader(data, comma); header != nil {
			return comma, header, 0
		}
	}
	comma = ','
	best := 0
	for _, candidate := range csvDelimiters {
		line := firstSeparatedURL(data, lines, candidate)
		switch {
		case line == 0:
		case best == 0 || line < best:
			comma, best, conflict = candidate, line, 0
		case line == best:
			conflict = line
		}
	}
	return comma, nil, conflict
}

// firstSeparatedURL returns the line of the first row in which comma separates
// a URL from another column, or 0.
func firstSeparatedURL(data []byte, lines [][]byte, comma rune) int {
	reader := newCSVReader(data, comma)
	for {
		record, err := reader.Read()
		if err != nil {
			return 0
		}
		line, _ := reader.FieldPos(0)
		quoted := isQuotedCSV(reader, lines, 0)
		if !quoted && strings.HasPrefix(strings.TrimSpace(record[0]), "#") {
			continue
		}
		if (quoted && len(record) > 1 && hasHTTPScheme(record[0])) || slices.ContainsFunc(record[1:], hasHTTPScheme) {
			return line
		}
	}
}

// isQuotedCSV reports whether a field of the last record was quoted. An empty
// field can start at the very end of its line.
func isQuotedCSV(reader *csv.Reader, lines [][]byte, field int) bool {
	line, column := reader.FieldPos(field)
	return bytes.HasPrefix(lines[line-1][min(column-1, len(lines[line-1])):], []byte{'"'})
}

func isBlankCSV(fields []string) bool {
	return strings.TrimSpace(strings.Join(fields, "")) == ""
}

func hasHTTPScheme(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

func looksLikeURL(value string) bool {
	value = strings.TrimSpace(value)
	return hasHTTPScheme(value) || (strings.Contains(value, ".") && !strings.ContainsAny(value, " \t\r\n"))
}

// csvURLColumn finds the URL column of a header row, using the same precedence
// as JSON fields. Plural names are accepted too.
func csvURLColumn(header []string) int {
	if slices.ContainsFunc(header, hasHTTPScheme) {
		return -1 // a download whose note happens to be "url"
	}
	for _, name := range jsonURLFieldNames {
		for i, field := range header {
			if normalized := normalizeJSONFieldName(field); normalized == name || normalized == name+"s" {
				return i
			}
		}
	}
	return -1
}

func readJSONURLs(r io.Reader, addURL func(string)) error {
	decoder := json.NewDecoder(r)
	var document any
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("failed to parse JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("failed to parse JSON: multiple JSON values")
		}
		return fmt.Errorf("failed to parse JSON: %w", err)
	}
	found, err := collectJSONURLs(document, addURL)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no URL entries found in JSON file")
	}
	return nil
}

// collectJSONURLs reads a list of entries, or an object holding its own URL,
// lists of entries, or both.
func collectJSONURLs(value any, addURL func(string)) (bool, error) {
	found := false
	switch value := value.(type) {
	case string:
		if strings.TrimSpace(value) != "" {
			addURL(value)
			found = true
		}
	case []any:
		for i, item := range value {
			itemFound, err := collectJSONEntry(item, addURL)
			if err != nil {
				return false, err
			}
			if !itemFound {
				return false, batchFormatErrorf("JSON entry %d has no URL; expected a string or an object with a %s field", i+1, strings.Join(jsonURLFieldNames, ", "))
			}
			found = true
		}
	case map[string]any:
		if url := jsonURLField(value); url != "" {
			addURL(url)
			found = true
		}
		for _, listName := range jsonURLListNames {
			for _, key := range matchingJSONKeys(value, listName) {
				listFound, err := collectJSONURLs(value[key], addURL)
				if err != nil {
					return false, batchFormatErrorf("%s: %v", listName, err)
				}
				found = found || listFound
			}
		}
	}
	return found, nil
}

// collectJSONEntry reads one download. Its own URL wins over nested lists,
// which may only be alternative links to the same file.
func collectJSONEntry(item any, addURL func(string)) (bool, error) {
	if object, ok := item.(map[string]any); ok {
		if url := jsonURLField(object); url != "" {
			addURL(url)
			return true, nil
		}
	}
	return collectJSONURLs(item, addURL)
}

func jsonURLField(object map[string]any) string {
	for _, fieldName := range jsonURLFieldNames {
		for _, key := range matchingJSONKeys(object, fieldName) {
			if url, ok := object[key].(string); ok && strings.TrimSpace(url) != "" {
				return url
			}
		}
	}
	return ""
}

func matchingJSONKeys(object map[string]any, normalizedName string) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		if normalizeJSONFieldName(key) == normalizedName {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func normalizeJSONFieldName(name string) string {
	normalized := strings.ToLower(strings.TrimSpace(name))
	normalized = strings.ReplaceAll(normalized, "-", "_")
	return strings.ReplaceAll(normalized, " ", "_")
}
