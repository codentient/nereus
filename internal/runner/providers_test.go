package runner

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// clearProviderKeys unsets every credential env var so a test controls the
// configured state exactly; t.Setenv restores the originals at cleanup.
func clearProviderKeys(t *testing.T) {
	t.Helper()
	for _, keys := range providerEnvKeys {
		for _, key := range keys {
			t.Setenv(key, "")
		}
	}
}

func TestKnownProviders(t *testing.T) {
	tests := []struct {
		name string
		set  map[string]string
		want []ProviderInfo
	}{
		{
			name: "no keys configured",
			set:  nil,
			want: []ProviderInfo{
				{Name: ProviderGemini, Configured: false},
				{Name: ProviderOpenAI, Configured: false},
				{Name: ProviderAnthropic, Configured: false},
			},
		},
		{
			name: "google key configures gemini",
			set:  map[string]string{"GOOGLE_API_KEY": "k"},
			want: []ProviderInfo{
				{Name: ProviderGemini, Configured: true},
				{Name: ProviderOpenAI, Configured: false},
				{Name: ProviderAnthropic, Configured: false},
			},
		},
		{
			name: "gemini key alone configures gemini",
			set:  map[string]string{"GEMINI_API_KEY": "k"},
			want: []ProviderInfo{
				{Name: ProviderGemini, Configured: true},
				{Name: ProviderOpenAI, Configured: false},
				{Name: ProviderAnthropic, Configured: false},
			},
		},
		{
			name: "openai key configures openai",
			set:  map[string]string{"OPENAI_API_KEY": "k"},
			want: []ProviderInfo{
				{Name: ProviderGemini, Configured: false},
				{Name: ProviderOpenAI, Configured: true},
				{Name: ProviderAnthropic, Configured: false},
			},
		},
		{
			name: "anthropic key configures anthropic",
			set:  map[string]string{"ANTHROPIC_API_KEY": "k"},
			want: []ProviderInfo{
				{Name: ProviderGemini, Configured: false},
				{Name: ProviderOpenAI, Configured: false},
				{Name: ProviderAnthropic, Configured: true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearProviderKeys(t)
			for key, value := range tt.set {
				t.Setenv(key, value)
			}
			assert.Equal(t, tt.want, KnownProviders())
		})
	}
}

func TestKnownProvidersOrder(t *testing.T) {
	names := make([]string, 0, 3)
	for _, p := range KnownProviders() {
		names = append(names, p.Name)
	}
	assert.Equal(t, providerOrder, names, "KnownProviders must list the supported providers in display order")
}

func TestKnownProvider(t *testing.T) {
	assert.True(t, knownProvider(ProviderGemini))
	assert.True(t, knownProvider(ProviderOpenAI))
	assert.True(t, knownProvider(ProviderAnthropic))
	assert.False(t, knownProvider("gpt5"))
	assert.False(t, knownProvider(""))
}
