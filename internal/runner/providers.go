package runner

import (
	"os"
	"slices"
)

// ProviderInfo describes one supported provider for the UI: the name an
// agent is configured with, and whether this process holds the API key the
// provider's SDK resolves from the environment.
type ProviderInfo struct {
	Name       string
	Configured bool
}

// providerOrder is the display order of the supported providers.
var providerOrder = []string{ProviderGemini, ProviderOpenAI, ProviderAnthropic}

// providerEnvKeys maps each provider to the environment variables its SDK
// accepts for credentials; the same resolution providerModel relies on when
// it builds a run's model with an empty client config.
var providerEnvKeys = map[string][]string{
	ProviderGemini:    {"GOOGLE_API_KEY", "GEMINI_API_KEY"},
	ProviderOpenAI:    {"OPENAI_API_KEY"},
	ProviderAnthropic: {"ANTHROPIC_API_KEY"},
}

// KnownProviders lists the supported providers in display order, resolving
// each one's credential state from the process environment at call time:
// a key can only be added with a restart, and callers must not cache a
// stale state.
func KnownProviders() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(providerOrder))
	for _, name := range providerOrder {
		out = append(out, ProviderInfo{Name: name, Configured: providerConfigured(name)})
	}
	return out
}

// providerConfigured reports whether any credential env var of provider is
// set to a non-empty value.
func providerConfigured(provider string) bool {
	return slices.ContainsFunc(providerEnvKeys[provider], func(key string) bool {
		return os.Getenv(key) != ""
	})
}

// knownProvider reports whether name is a provider the runner supports.
func knownProvider(name string) bool {
	_, ok := providerEnvKeys[name]
	return ok
}
