package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// geminiServer serves the genai model-list shape, paginating once through
// pageToken so the drain loop is exercised.
func geminiServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models":        []map[string]any{{"name": "models/gemini-2.5-pro"}, {"name": "models/gemini-2.0-flash"}},
				"nextPageToken": "page2",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{{"name": "models/gemini-2.5-flash"}},
		})
	}))
}

func TestListModelsGemini(t *testing.T) {
	srv := geminiServer(t)
	defer srv.Close()
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL+"/")

	names, err := listModels(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro", "gemini-2.0-flash", "gemini-2.5-flash"}, names,
		"page tokens must be drained and the models/ prefix stripped")
}

func TestListModelsGeminiKeyRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": 403, "message": "key invalid", "status": "PERMISSION_DENIED"},
		})
	}))
	defer srv.Close()
	t.Setenv("GOOGLE_API_KEY", "bad-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL+"/")

	_, err := listModels(context.Background(), ProviderGemini)
	require.Error(t, err)
	status, ok := errorStatus(err)
	assert.True(t, ok)
	assert.Equal(t, 403, status)
}

func TestListModelsOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "gpt-5"}, {"id": "gpt-4o"}},
		})
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	names, err := listModels(context.Background(), ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-5", "gpt-4o"}, names)
}

func TestListModelsOpenAICapsAtMaxModels(t *testing.T) {
	models := make([]map[string]any, catalogMaxModels+50)
	for i := range models {
		models[i] = map[string]any{"id": "model-" + strconv.Itoa(i)}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	names, err := listModels(context.Background(), ProviderOpenAI)
	require.NoError(t, err)
	assert.Len(t, names, catalogMaxModels, "the model cap bounds a pathological response")
}

func TestListModelsOpenAIAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "invalid key", "type": "authentication_error"},
		})
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "bad-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	_, err := listModels(context.Background(), ProviderOpenAI)
	require.Error(t, err)
	status, ok := errorStatus(err)
	assert.True(t, ok)
	assert.Equal(t, 401, status)
}

func TestListModelsAnthropic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":           "claude-sonnet-4-5",
					"type":         "model",
					"display_name": "Claude Sonnet 4.5",
					"created_at":   "2026-01-01T00:00:00Z",
				},
			},
			"has_more": false,
			"first_id": "claude-sonnet-4-5",
			"last_id":  "claude-sonnet-4-5",
		})
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	names, err := listModels(context.Background(), ProviderAnthropic)
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-sonnet-4-5"}, names)
}

func TestModelsEndToEndThroughCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": "gpt-5"}}})
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	catalog := NewModelCatalog()
	names, err := catalog.Models(context.Background(), ProviderOpenAI)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-5"}, names)
}
func TestListModelsAnthropicAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "authentication_error", "message": "invalid key"},
		})
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "bad-key")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	_, err := listModels(context.Background(), ProviderAnthropic)
	require.Error(t, err)
	status, ok := errorStatus(err)
	assert.True(t, ok)
	assert.Equal(t, 401, status)
}

func TestListModelsGeminiCapsAtMaxModels(t *testing.T) {
	models := make([]map[string]any, catalogMaxModels+10)
	for i := range models {
		models[i] = map[string]any{"name": "models/model-" + strconv.Itoa(i)}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
	}))
	defer srv.Close()
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL+"/")

	names, err := listModels(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Len(t, names, catalogMaxModels)
}

func TestListModelsGeminiRequestFailure(t *testing.T) {
	// An unreachable endpoint fails the list request; the error surfaces
	// readably rather than panicking or hanging.
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "http://[::1]:99999")

	_, err := listModels(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnknownProvider)
}

func TestListModelsAnthropicCapsAtMaxModels(t *testing.T) {
	models := make([]map[string]any, catalogMaxModels+10)
	for i := range models {
		models[i] = map[string]any{"id": "claude-model-" + strconv.Itoa(i), "type": "model"}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": models, "has_more": false})
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	names, err := listModels(context.Background(), ProviderAnthropic)
	require.NoError(t, err)
	assert.Len(t, names, catalogMaxModels, "the model cap bounds a pathological response")
}
