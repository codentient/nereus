package config

import (
	"flag"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    Config
		wantErr string
		isHelp  bool
	}{
		{
			name: "defaults",
			args: nil,
			want: Config{Addr: DefaultAddr, DataDir: DefaultDataDir},
		},
		{
			name: "both flags overridden",
			args: []string{"--addr", "127.0.0.1:9000", "--data-dir", "/srv/nereus"},
			want: Config{Addr: "127.0.0.1:9000", DataDir: "/srv/nereus"},
		},
		{
			name: "env-file flag parsed",
			args: []string{"--env-file", "./deploy/secrets.env"},
			want: Config{Addr: DefaultAddr, DataDir: DefaultDataDir, EnvFile: "./deploy/secrets.env"},
		},
		{
			name: "single dash forms",
			args: []string{"-addr", ":8080", "-data-dir", "data"},
			want: Config{Addr: ":8080", DataDir: "data"},
		},
		{
			name:    "unknown flag",
			args:    []string{"--nope"},
			wantErr: "flag provided but not defined: -nope",
		},
		{
			name:    "empty addr rejected",
			args:    []string{"--addr", ""},
			wantErr: "--addr must not be empty",
		},
		{
			name:    "empty data-dir rejected",
			args:    []string{"--data-dir", ""},
			wantErr: "--data-dir must not be empty",
		},
		{
			name:   "help requests exit cleanly",
			args:   []string{"-h"},
			isHelp: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			got, err := Parse(tt.args, &out)
			switch {
			case tt.isHelp:
				require.ErrorIs(t, err, flag.ErrHelp)
				assert.Contains(t, out.String(), "-addr")
				assert.Contains(t, out.String(), "-data-dir")
				assert.Contains(t, out.String(), "-env-file")
			case tt.wantErr != "":
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				assert.Equal(t, Config{}, got)
			default:
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestParseUsageGoesToWriter(t *testing.T) {
	var out strings.Builder
	_, err := Parse([]string{"--help"}, &out)
	require.ErrorIs(t, err, flag.ErrHelp)
	assert.NotEmpty(t, out.String(), "flag usage must be written to the provided writer")
}
