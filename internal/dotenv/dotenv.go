// Package dotenv parses dotenv-format environment files and applies them
// to the process environment without overwriting variables that are
// already set.
package dotenv

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// Load reads the env file at path and applies its assignments to the
// process environment, returning how many variables were set. Variables
// already present in the environment are never overwritten — the
// operator's shell wins over the file; when a file repeats a key, the
// last assignment wins.
//
// A file that cannot be opened or parsed is an error. Errors name the
// file and, for malformed lines, the line number, but never a value.
func Load(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open env file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	assignments, err := Parse(f)
	if err != nil {
		return 0, fmt.Errorf("env file %q: %w", path, err)
	}

	// Collapse duplicates first: applying in file order would let the
	// first assignment block later ones from winning.
	values := make(map[string]string, len(assignments))
	for _, a := range assignments {
		values[a.Key] = a.Value
	}

	applied := 0
	for key, value := range values {
		if _, ok := os.LookupEnv(key); ok {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return applied, fmt.Errorf("set env %s: %w", key, err)
		}
		applied++
	}
	return applied, nil
}

// Assignment is one KEY=VALUE pair read from a dotenv file. Assignments
// come back in file order; when a file repeats a key, the last assignment
// wins.
type Assignment struct {
	Key   string
	Value string
}

// Parse reads dotenv content from r and returns its assignments in file
// order.
//
// The grammar is deliberately minimal — a credentials file, not a
// scripting language:
//
//   - Blank lines and lines whose first non-space character is # are
//     skipped; in bare values a # starts a trailing comment. Only ASCII
//     space and tab count as whitespace: Unicode spaces (NBSP and
//     friends) are part of keys and values, never silently trimmed.
//   - An optional "export " prefix may precede KEY.
//   - KEY must match [A-Za-z_][A-Za-z0-9_]*; whitespace around = is
//     allowed.
//   - VALUE is bare (trailing whitespace and #-comments trimmed),
//     single-quoted (fully literal), or double-quoted (with \n, \t, \",
//     and \\ escapes; surrounding whitespace preserved). After a closing
//     quote only whitespace and a #-comment may follow.
//   - CRLF line endings and a leading UTF-8 BOM are tolerated.
//
// There is no variable interpolation: $ is an ordinary character.
// Malformed lines fail with an error naming the line number. Error
// messages never include file content, so a secret sitting on a bad line
// cannot leak into logs.
func Parse(r io.Reader) ([]Assignment, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read env content: %w", err)
	}
	// Editors and tools on other platforms write BOMs and CRLF endings;
	// tolerating both keeps real-world files working.
	text := strings.TrimPrefix(string(data), "\ufeff")

	var out []Assignment
	for i, line := range strings.Split(text, "\n") {
		lineNum := i + 1
		trimmed := strings.Trim(strings.TrimSuffix(line, "\r"), " \t")
		// A lone CR means a classic-Mac file; merging it into a value
		// would silently misparse, so it fails loudly instead.
		if strings.ContainsRune(trimmed, '\r') {
			return nil, fmt.Errorf("line %d: unsupported carriage return", lineNum)
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		trimmed = trimExportPrefix(trimmed)

		eq := strings.IndexByte(trimmed, '=')
		if eq < 0 {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE assignment", lineNum)
		}
		key := strings.Trim(trimmed[:eq], " \t")
		if !validKey(key) {
			return nil, fmt.Errorf("line %d: invalid variable name", lineNum)
		}
		value, err := parseValue(trimmed[eq+1:], lineNum)
		if err != nil {
			return nil, err
		}
		out = append(out, Assignment{Key: key, Value: value})
	}
	return out, nil
}

// trimExportPrefix strips an optional "export" keyword followed by
// whitespace. "exportFOO=1" is a plain assignment for the key exportFOO,
// so the keyword only counts when whitespace follows it.
func trimExportPrefix(line string) string {
	const keyword = "export"
	if !strings.HasPrefix(line, keyword) {
		return line
	}
	rest := line[len(keyword):]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return line
	}
	return strings.TrimLeft(rest, " \t")
}

// validKey reports whether key matches [A-Za-z_][A-Za-z0-9_]*.
func validKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseValue parses the text after the = of an assignment.
func parseValue(rest string, lineNum int) (string, error) {
	rest = strings.TrimLeft(rest, " \t")
	if rest == "" {
		return "", nil
	}
	switch rest[0] {
	case '\'':
		end := strings.IndexByte(rest[1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("line %d: unterminated quoted value", lineNum)
		}
		if err := checkQuotedTrailing(rest[2+end:], lineNum); err != nil {
			return "", err
		}
		return rest[1 : 1+end], nil
	case '"':
		value, trailing, err := scanDoubleQuoted(rest[1:], lineNum)
		if err != nil {
			return "", err
		}
		if err := checkQuotedTrailing(trailing, lineNum); err != nil {
			return "", err
		}
		return value, nil
	default:
		// Bare value: the first # starts a trailing comment. Keys with
		// # in them must be quoted; that is documented in the README.
		if hash := strings.IndexByte(rest, '#'); hash >= 0 {
			rest = rest[:hash]
		}
		return strings.TrimRight(rest, " \t"), nil
	}
}

// checkQuotedTrailing rejects anything but whitespace and a #-comment
// after a closing quote, so typos fail loudly instead of being silently
// dropped.
func checkQuotedTrailing(trailing string, lineNum int) error {
	trailing = strings.TrimLeft(trailing, " \t")
	if trailing == "" || strings.HasPrefix(trailing, "#") {
		return nil
	}
	return fmt.Errorf("line %d: unexpected content after quoted value", lineNum)
}

// scanDoubleQuoted scans a double-quoted value's content, s being the
// text after the opening quote. It returns the decoded value and the
// text after the closing quote.
func scanDoubleQuoted(s string, lineNum int) (value, trailing string, err error) {
	var b strings.Builder
	// A classic loop, not range-over-int: i++ below must skip the
	// character consumed by an escape sequence.
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			if i+1 >= len(s) {
				// Trailing backslash: fall through to the
				// unterminated error below.
				break
			}
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			default:
				return "", "", fmt.Errorf("line %d: unknown escape sequence", lineNum)
			}
			i++
		default:
			b.WriteByte(s[i])
		}
	}
	return "", "", fmt.Errorf("line %d: unterminated quoted value", lineNum)
}
