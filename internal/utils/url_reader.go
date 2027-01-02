package utils

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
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

// readCSVURLs rejects rows it cannot read reliably. Skipping or guessing would
// silently lose a download or fetch the wrong URL.
func readCSVURLs(r io.Reader, addURL func(string)) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	reader := newCSVReader(data, csvDelimiter(data))
	lines := bytes.Split(data, []byte("\n"))

	urlColumn, columns := -1, 0
	firstRecord := true
	for {
		record, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to parse CSV: %w", err)
		}
		line, _ := reader.FieldPos(0)
		if strings.TrimSpace(strings.Join(record, "")) == "" {
			continue
		}
		if isCSVComment(record) && (urlColumn < 0 || !slices.ContainsFunc(record, hasHTTPScheme)) {
			continue
		}

		isFirst := firstRecord
		firstRecord = false
		if isFirst {
			if urlColumn = csvURLColumn(record); urlColumn >= 0 {
				columns = len(record)
				continue
			}
		}

		if urlColumn >= 0 {
			if columns == 1 {
				// Nothing else can share the row, so separators belong to the URL.
				addURL(strings.Join(record, string(reader.Comma)))
				continue
			}
			if urlColumn >= len(record) || strings.TrimSpace(record[urlColumn]) == "" {
				return fmt.Errorf("CSV line %d is missing URL column %d", line, urlColumn+1)
			}
			if len(record) > columns && strings.TrimSpace(strings.Join(record[columns:], "")) != "" {
				return fmt.Errorf("CSV line %d has more columns than the header; quote values that contain %q", line, reader.Comma)
			}
			addURL(record[urlColumn])
			continue
		}

		if len(record) == 1 {
			for _, url := range strings.Fields(record[0]) {
				addURL(url)
			}
			continue
		}
		found := false
		for i, field := range record {
			if !hasHTTPScheme(field) {
				continue
			}
			// An unquoted URL can itself contain the separator, so the next field
			// may be the rest of the URL.
			fieldLine, column := reader.FieldPos(i)
			quoted := lines[fieldLine-1][column-1] == '"'
			if !quoted && i+1 < len(record) && strings.TrimSpace(record[i+1]) != "" && !hasHTTPScheme(record[i+1]) {
				return fmt.Errorf("CSV line %d: cannot tell where the URL ends; quote it or add a header row with a url column", line)
			}
			addURL(field)
			found = true
		}
		// The first row may be a header without a recognized URL column.
		if !found && !isFirst {
			return fmt.Errorf("CSV line %d has no URL", line)
		}
	}
}

func newCSVReader(data []byte, comma rune) *csv.Reader {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.Comma = comma
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	reader.TrimLeadingSpace = true
	return reader
}

// csvDelimiter detects semicolon and tab separated exports from the first row.
func csvDelimiter(data []byte) rune {
	for _, comma := range []rune{',', ';', '\t'} {
		reader := newCSVReader(data, comma)
		record, err := reader.Read()
		for err == nil && (isCSVComment(record) || strings.TrimSpace(strings.Join(record, "")) == "") {
			record, err = reader.Read()
		}
		if err != nil {
			continue
		}
		// A URL may contain a separator, so only a URL in a later column counts.
		if csvURLColumn(record) >= 0 || slices.ContainsFunc(record[1:], hasHTTPScheme) {
			return comma
		}
	}
	return ','
}

func isCSVComment(record []string) bool {
	return strings.HasPrefix(strings.TrimSpace(record[0]), "#")
}

func hasHTTPScheme(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

// csvURLColumn finds the URL column of a header row, using the same precedence
// as JSON fields. Plural names are accepted too.
func csvURLColumn(header []string) int {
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
				return false, fmt.Errorf("JSON entry %d has no URL; expected a string or an object with a %s field", i+1, strings.Join(jsonURLFieldNames, ", "))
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
					return false, fmt.Errorf("%s: %w", key, err)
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
