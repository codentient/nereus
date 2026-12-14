package dotenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []Assignment
		wantErr string
	}{
		{name: "simple assignment", content: "FOO=bar", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{
			name:    "multiple lines keep file order",
			content: "A=1\nB=2\nC=3",
			want:    []Assignment{{Key: "A", Value: "1"}, {Key: "B", Value: "2"}, {Key: "C", Value: "3"}},
		},
		{name: "empty value", content: "FOO=", want: []Assignment{{Key: "FOO", Value: ""}}},
		{name: "whitespace around equals", content: "FOO = bar", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{name: "empty file yields nothing", content: ""},
		{name: "blank lines skipped", content: "\n\nFOO=bar\n\n", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{
			name:    "comment lines skipped",
			content: "# top\n   # indented\nFOO=bar",
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{name: "bare trailing comment", content: "FOO=bar # note", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{name: "comment-only value is empty", content: "FOO=# nothing", want: []Assignment{{Key: "FOO", Value: ""}}},
		{
			name:    "export prefix with space",
			content: "export FOO=bar",
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{
			name:    "export prefix with tab and indentation",
			content: "\texport\tFOO=bar",
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{
			name:    "export keyword is not stripped from a longer name",
			content: "exportFOO=bar",
			want:    []Assignment{{Key: "exportFOO", Value: "bar"}},
		},
		{
			name:    "single quotes are literal",
			content: "FOO='literal # not comment $HOME'",
			want:    []Assignment{{Key: "FOO", Value: "literal # not comment $HOME"}},
		},
		{name: "empty single-quoted value", content: "FOO=''", want: []Assignment{{Key: "FOO", Value: ""}}},
		{
			name:    "double-quote escapes",
			content: `FOO="a\nb\tc\"d\\e"`,
			want:    []Assignment{{Key: "FOO", Value: "a\nb\tc\"d\\e"}},
		},
		{
			name:    "double quotes preserve inner whitespace",
			content: `FOO="  spaced  "`,
			want:    []Assignment{{Key: "FOO", Value: "  spaced  "}},
		},
		{
			name:    "double-quoted value followed by comment",
			content: `FOO="bar" # note`,
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{
			name:    "single-quoted value followed by comment",
			content: "FOO='bar' # note",
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{name: "bare value keeps inner spaces", content: "FOO=a b", want: []Assignment{{Key: "FOO", Value: "a b"}}},
		{name: "bare value trailing spaces trimmed", content: "FOO=bar\t\t", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{
			name:    "CRLF line endings",
			content: "FOO=bar\r\nBAZ=qux\r\n",
			want:    []Assignment{{Key: "FOO", Value: "bar"}, {Key: "BAZ", Value: "qux"}},
		},
		{
			name:    "lone carriage return is rejected, not merged",
			content: "FOO=bar\rBAZ=qux",
			wantErr: "line 1: unsupported carriage return",
		},
		{
			name:    "unicode space is part of a bare value",
			content: "FOO=bar\u00a0",
			want:    []Assignment{{Key: "FOO", Value: "bar\u00a0"}},
		},
		{
			name:    "unicode space before a key is invalid",
			content: "\u00a0FOO=bar",
			wantErr: "line 1: invalid variable name",
		},
		{
			name:    "leading BOM tolerated",
			content: "\ufeffFOO=bar",
			want:    []Assignment{{Key: "FOO", Value: "bar"}},
		},
		{name: "no trailing newline", content: "FOO=bar", want: []Assignment{{Key: "FOO", Value: "bar"}}},
		{
			name:    "dollar signs are literal, no interpolation",
			content: "FOO=$OTHER ${MISSING} plain",
			want:    []Assignment{{Key: "FOO", Value: "$OTHER ${MISSING} plain"}},
		},
		{name: "line without equals", content: "just text", wantErr: "line 1: expected KEY=VALUE assignment"},
		{name: "empty key", content: "=bar", wantErr: "line 1: invalid variable name"},
		{name: "space in key", content: "FOO BAR=1", wantErr: "line 1: invalid variable name"},
		{name: "dash in key", content: "FOO-BAR=1", wantErr: "line 1: invalid variable name"},
		{name: "digit-leading key", content: "1FOO=bar", wantErr: "line 1: invalid variable name"},
		{name: "unterminated single quote", content: "FOO='abc", wantErr: "line 1: unterminated quoted value"},
		{name: "unterminated double quote", content: `FOO="abc`, wantErr: "line 1: unterminated quoted value"},
		{name: "trailing backslash", content: `FOO="abc\`, wantErr: "line 1: unterminated quoted value"},
		{name: "unknown escape", content: `FOO="a\qb"`, wantErr: "line 1: unknown escape sequence"},
		{name: "content after single-quoted value", content: "FOO='a' x", wantErr: "line 1: unexpected content after quoted value"},
		{name: "content after double-quoted value", content: `FOO="a" x`, wantErr: "line 1: unexpected content after quoted value"},
		{
			name:    "error names the offending line",
			content: "A=1\nB=2\nbroken",
			wantErr: "line 3: expected KEY=VALUE assignment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(strings.NewReader(tt.content))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseNeverEchoesLineContent(t *testing.T) {
	// A malformed line must not put the file's content — potentially a
	// secret — into the error.
	_, err := Parse(strings.NewReader("SECRET=hunter2\nbroken line"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "line 2")
	assert.NotContains(t, err.Error(), "hunter2")
	assert.NotContains(t, err.Error(), "broken line")
}

func writeEnvFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	// 0o600: env files hold credentials and must not be world-readable.
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()

	t.Run("applies unset variables", func(t *testing.T) {
		path := writeEnvFile(t, dir, "a.env", "NEREUS_DOTENV_TEST_A=alpha\nNEREUS_DOTENV_TEST_B=beta")
		t.Cleanup(func() {
			_ = os.Unsetenv("NEREUS_DOTENV_TEST_A")
			_ = os.Unsetenv("NEREUS_DOTENV_TEST_B")
		})
		n, err := Load(path)
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		assert.Equal(t, "alpha", os.Getenv("NEREUS_DOTENV_TEST_A"))
		assert.Equal(t, "beta", os.Getenv("NEREUS_DOTENV_TEST_B"))
	})

	t.Run("existing environment wins", func(t *testing.T) {
		t.Setenv("NEREUS_DOTENV_TEST_A", "from-shell")
		t.Cleanup(func() { _ = os.Unsetenv("NEREUS_DOTENV_TEST_B") })
		path := writeEnvFile(t, dir, "b.env", "NEREUS_DOTENV_TEST_A=from-file\nNEREUS_DOTENV_TEST_B=beta")
		n, err := Load(path)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "only the unset variable is applied")
		assert.Equal(t, "from-shell", os.Getenv("NEREUS_DOTENV_TEST_A"))
		assert.Equal(t, "beta", os.Getenv("NEREUS_DOTENV_TEST_B"))
	})

	t.Run("empty value is applied", func(t *testing.T) {
		path := writeEnvFile(t, dir, "c.env", "NEREUS_DOTENV_TEST_C=")
		t.Cleanup(func() { _ = os.Unsetenv("NEREUS_DOTENV_TEST_C") })
		n, err := Load(path)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		value, ok := os.LookupEnv("NEREUS_DOTENV_TEST_C")
		require.True(t, ok, "empty value must still be set, not skipped")
		assert.Equal(t, "", value)
	})

	t.Run("duplicate keys last wins", func(t *testing.T) {
		path := writeEnvFile(t, dir, "d.env", "NEREUS_DOTENV_TEST_D=one\nNEREUS_DOTENV_TEST_D=two")
		t.Cleanup(func() { _ = os.Unsetenv("NEREUS_DOTENV_TEST_D") })
		n, err := Load(path)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.Equal(t, "two", os.Getenv("NEREUS_DOTENV_TEST_D"))
	})

	t.Run("missing file errors naming the path", func(t *testing.T) {
		missing := filepath.Join(dir, "nope.env")
		_, err := Load(missing)
		require.Error(t, err)
		assert.ErrorContains(t, err, "open env file")
		assert.ErrorContains(t, err, missing)
	})

	t.Run("malformed file errors with line number and no value", func(t *testing.T) {
		path := writeEnvFile(t, dir, "bad.env", "NEREUS_DOTENV_TEST_SECRET=leaked-value\nbroken line")
		t.Cleanup(func() { _ = os.Unsetenv("NEREUS_DOTENV_TEST_SECRET") })
		_, err := Load(path)
		require.Error(t, err)
		assert.ErrorContains(t, err, path)
		assert.ErrorContains(t, err, "line 2")
		assert.NotContains(t, err.Error(), "leaked-value")
	})
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestParseReadError(t *testing.T) {
	_, err := Parse(failReader{})
	require.Error(t, err)
	assert.ErrorContains(t, err, "read env content")
}
