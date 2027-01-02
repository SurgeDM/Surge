package clipboard

import (
	"strconv"
	"strings"

	"github.com/atotto/clipboard"
)

var clipboardReadAll = clipboard.ReadAll

// Read returns the current text content of the system clipboard.
func Read() (string, error) {
	return clipboardReadAll()
}

// Write copies the given text to the system clipboard.
func Write(text string) error {
	return clipboard.WriteAll(text)
}

// ParseCurl extracts the first HTTP(S) URL and request headers from a copied cURL command.
func ParseCurl(text string) (string, map[string]string) {
	headers := make(map[string]string)
	args, ok := strings.CutPrefix(strings.TrimSpace(text), "curl ")
	if !ok {
		return "", headers
	}

	var url string
	for args != "" {
		var arg string
		arg, args = nextCurlArg(args)
		if arg == "-H" || arg == "--header" {
			arg, args = nextCurlArg(args)
			if name, value, ok := strings.Cut(arg, ":"); ok {
				headers[strings.TrimSpace(name)] = strings.TrimSpace(value)
			}
			continue
		}
		scheme, _, found := strings.Cut(arg, "://")
		if url == "" && found && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) {
			url = arg
		}
	}
	return url, headers
}

// nextCurlArg reads one argument without evaluating shell expressions.
func nextCurlArg(args string) (string, string) {
	args = strings.TrimLeft(args, " \t\r\n")
	if args != "" && strings.ContainsRune(";|&", rune(args[0])) {
		return "", ""
	}
	var word strings.Builder
	var quote byte
	var ansiC bool
	for i := 0; i < len(args); i++ {
		c := args[i]
		switch {
		case quote == 0 && c == '$' && i+1 < len(args) && args[i+1] == '\'':
			quote = '\''
			ansiC = true
			i++
		case ansiC && c == '\\':
			i += writeANSIEscape(&word, args[i:]) - 1
		case c == '\\' && quote != '\'' && i+1 < len(args):
			i++
			if args[i] == '\n' {
				continue
			}
			if quote == '"' && !strings.ContainsRune("\\\"$`", rune(args[i])) {
				word.WriteByte('\\')
			}
			word.WriteByte(args[i])
		case quote != 0 && c == quote:
			quote = 0
			ansiC = false
			if i+1 < len(args) && strings.ContainsRune(";|&", rune(args[i+1])) {
				return word.String(), ""
			}
		case quote != 0:
			word.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			return word.String(), args[i+1:]
		default:
			word.WriteByte(c)
		}
	}
	return word.String(), ""
}

// writeANSIEscape decodes one backslash escape in a Bash $'...' argument
// and returns the number of input bytes consumed.
func writeANSIEscape(word *strings.Builder, s string) int {
	if strings.HasPrefix(s, `\"`) {
		word.WriteByte('"')
		return 2
	}
	value, multibyte, rest, err := strconv.UnquoteChar(s, '\'')
	switch {
	case err != nil:
		// Leave unrecognized escapes intact and keep scanning for the closing quote.
		word.WriteByte('\\')
		return 1
	case multibyte:
		word.WriteRune(value)
	default:
		word.WriteByte(byte(value))
	}
	return len(s) - len(rest)
}
