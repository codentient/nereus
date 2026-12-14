package main

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunDispatch(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantOut    string
		wantErr    string
		wantStderr string
		isHelp     bool
	}{
		{
			name:       "no command prints usage and errors",
			args:       nil,
			wantErr:    "missing command",
			wantStderr: "usage: nereus",
		},
		{
			name:    "version prints to stdout",
			args:    []string{"version"},
			wantOut: "nereus dev\n",
		},
		{
			name:    "help prints usage",
			args:    []string{"help"},
			wantOut: "usage: nereus <command>",
		},
		{
			name:    "top-level -h is help",
			args:    []string{"-h"},
			wantOut: "usage: nereus <command>",
		},
		{
			name:       "unknown command errors",
			args:       []string{"bogus"},
			wantErr:    `unknown command "bogus"`,
			wantStderr: "usage: nereus",
		},
		{
			name:       "serve with bad flag errors",
			args:       []string{"serve", "--nope"},
			wantErr:    "flag provided but not defined: -nope",
			wantStderr: "Usage of serve:",
		},
		{
			name:   "serve -h asks for clean exit",
			args:   []string{"serve", "-h"},
			isHelp: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := run(tt.args, &stdout, &stderr)
			switch {
			case tt.isHelp:
				require.ErrorIs(t, err, flag.ErrHelp)
				assert.Contains(t, stderr.String(), "-addr")
			case tt.wantErr != "":
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				if tt.wantStderr != "" {
					assert.Contains(t, stderr.String(), tt.wantStderr)
				}
			default:
				require.NoError(t, err)
				assert.Contains(t, stdout.String(), tt.wantOut)
			}
		})
	}
}

func TestExitCode(t *testing.T) {
	var stdout, stderr strings.Builder
	assert.Equal(t, 0, exitCode([]string{"version"}, &stdout, &stderr))
	assert.Equal(t, 0, exitCode([]string{"serve", "-h"}, &stdout, &stderr), "help exits cleanly")

	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, 1, exitCode([]string{"bogus"}, &stdout, &stderr))
	assert.Contains(t, stderr.String(), `nereus: unknown command "bogus"`)
}

func TestRunServeHappyPath(t *testing.T) {
	// A cancelled context exercises the full serve path — flag parsing,
	// listener bind, and graceful shutdown — without blocking the test.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", t.TempDir()}, io.Discard)
	require.NoError(t, err)
}

func TestRunServeRejectsEmptyDataDir(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := runServe(ctx, []string{"--data-dir", ""}, io.Discard)
	require.Error(t, err)
	assert.ErrorContains(t, err, "--data-dir must not be empty")
}

func TestRunServeRejectsFileDataDir(t *testing.T) {
	// A data dir that is a regular file: the store cannot open it, and
	// the serve path fails cleanly instead of half-starting.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	err := runServe(ctx, []string{"--data-dir", file}, io.Discard)
	require.Error(t, err)
	assert.ErrorContains(t, err, "create data dir")
}

func TestRunServeLoadsEnvFile(t *testing.T) {
	// An explicit --env-file loads its variables into the process environment.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "custom.env")
	require.NoError(t, os.WriteFile(envPath, []byte("NEREUS_MAIN_TEST_KEY=from-file\n"), 0o600))
	t.Cleanup(func() { _ = os.Unsetenv("NEREUS_MAIN_TEST_KEY") })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", t.TempDir(), "--env-file", envPath}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "from-file", os.Getenv("NEREUS_MAIN_TEST_KEY"))
}

func TestRunServeEnvFilePrecedence(t *testing.T) {
	// The exported environment wins over the file.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "custom.env")
	require.NoError(t, os.WriteFile(envPath, []byte("NEREUS_MAIN_TEST_PRE=from-file\n"), 0o600))
	t.Setenv("NEREUS_MAIN_TEST_PRE", "from-shell")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", t.TempDir(), "--env-file", envPath}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "from-shell", os.Getenv("NEREUS_MAIN_TEST_PRE"))
}

func TestRunServeMissingEnvFile(t *testing.T) {
	// An explicit but nonexistent file is fatal, names the path, and
	// leaves no side effects: the load fails before the store opens.
	missing := filepath.Join(t.TempDir(), "nope.env")
	dataDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", dataDir, "--env-file", missing}, io.Discard)
	require.Error(t, err)
	assert.ErrorContains(t, err, "open env file")
	assert.ErrorContains(t, err, missing)
	entries, err := os.ReadDir(dataDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "failed env load must leave the data dir untouched")
}

func TestRunServeMalformedEnvFile(t *testing.T) {
	// A malformed file stops startup, names the line without echoing any
	// content — including the malformed line's own text — and applies
	// nothing.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "bad.env")
	require.NoError(t, os.WriteFile(envPath, []byte("NEREUS_MAIN_TEST_SECRET=leaked\nTOPSECRET super-secret-value\n"), 0o600))
	dataDir := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", dataDir, "--env-file", envPath}, io.Discard)
	require.Error(t, err)
	assert.ErrorContains(t, err, "line 2")
	assert.NotContains(t, err.Error(), "leaked")
	assert.NotContains(t, err.Error(), "super-secret-value")
	assert.NotContains(t, err.Error(), "TOPSECRET")
	_, set := os.LookupEnv("NEREUS_MAIN_TEST_SECRET")
	assert.False(t, set, "a failed parse applies nothing")
	entries, err := os.ReadDir(dataDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "failed env load must leave the data dir untouched")
}

func TestRunServeDefaultEnvFileUnusable(t *testing.T) {
	// A default .env that exists but cannot be read is fatal, not a
	// no-op: only a missing file is tolerated.
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".env"), 0o755))
	t.Chdir(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", filepath.Join(dir, "data")}, io.Discard)
	require.Error(t, err)
	assert.ErrorContains(t, err, "read env content")
}

func TestRunServeDefaultEnvFile(t *testing.T) {
	// The working-directory .env loads without any flag.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("NEREUS_MAIN_TEST_DEFAULT=hit\n"), 0o600))
	t.Cleanup(func() { _ = os.Unsetenv("NEREUS_MAIN_TEST_DEFAULT") })
	t.Chdir(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServe(ctx, []string{"--addr", "127.0.0.1:0", "--data-dir", filepath.Join(dir, "data")}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "hit", os.Getenv("NEREUS_MAIN_TEST_DEFAULT"))
}
