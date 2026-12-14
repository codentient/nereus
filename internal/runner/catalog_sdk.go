package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"google.golang.org/genai"
)

// listModels fetches one provider's model names through its SDK, with
// environment-resolved credentials — the same resolution providerModel
// relies on when it builds a run's model.
func listModels(ctx context.Context, provider string) ([]string, error) {
	switch provider {
	case ProviderGemini:
		client, err := genai.NewClient(ctx, &genai.ClientConfig{})
		if err != nil {
			return nil, fmt.Errorf("runner: gemini client: %w", err)
		}
		return geminiModelNames(ctx, client)
	case ProviderOpenAI:
		// The catalog owns the retry budget (design D8); the SDK's own
		// retries would multiply it.
		return openaiModelNames(ctx, openai.NewClient(openaioption.WithMaxRetries(0)))
	case ProviderAnthropic:
		return anthropicModelNames(ctx, anthropic.NewClient(anthropicoption.WithMaxRetries(0)))
	default:
		return nil, fmt.Errorf("runner: %w %q", ErrUnknownProvider, provider)
	}
}

// geminiModelNames drains the gemini list API up to the catalog's caps and
// maps each model to its bare name: the API returns "models/<name>", while
// a run's configuration names the model bare.
func geminiModelNames(ctx context.Context, client *genai.Client) ([]string, error) {
	var names []string
	token := ""
	for range catalogMaxPages {
		page, err := client.Models.List(ctx, &genai.ListModelsConfig{PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, m := range page.Items {
			names = append(names, strings.TrimPrefix(m.Name, "models/"))
			if len(names) >= catalogMaxModels {
				return names, nil
			}
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}
	return names, nil
}

// openaiModelNames drains the OpenAI list API up to the catalog's caps.
// The API serves the whole list in one page in practice, and the model cap
// plus the attempt timeout bound the drain, so no separate page counter is
// needed (design D2's "a few pages").
func openaiModelNames(ctx context.Context, client openai.Client) ([]string, error) {
	pager := client.Models.ListAutoPaging(ctx)
	var names []string
	for pager.Next() {
		names = append(names, pager.Current().ID)
		if len(names) >= catalogMaxModels {
			break
		}
	}
	if err := pager.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

// anthropicModelNames drains the Anthropic list API up to the catalog's
// caps; like the OpenAI list, one page in practice, bounded by the model
// cap and the attempt timeout.
func anthropicModelNames(ctx context.Context, client anthropic.Client) ([]string, error) {
	pager := client.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	var names []string
	for pager.Next() {
		names = append(names, pager.Current().ID)
		if len(names) >= catalogMaxModels {
			break
		}
	}
	if err := pager.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

// errorStatus extracts an HTTP status from a provider SDK error: genai
// carries it on APIError.Code, the openai and anthropic SDKs on
// Error.StatusCode. An error without a status — a network fault the SDK
// does not classify — reports false, and transientError treats it as
// retryable.
func errorStatus(err error) (int, bool) {
	// The genai SDK returns APIError by value, so the target is the value
	// type, not a pointer to it.
	var ge genai.APIError
	if errors.As(err, &ge) {
		return ge.Code, true
	}
	var oe *openai.Error
	if errors.As(err, &oe) {
		return oe.StatusCode, true
	}
	var ae *anthropic.Error
	if errors.As(err, &ae) {
		return ae.StatusCode, true
	}
	return 0, false
}
