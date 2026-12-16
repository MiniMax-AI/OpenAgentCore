package modelinfo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Endpoint is where a model is served and how it is called.
type Endpoint struct {
	Protocol string // "openai-completions", or the Messages protocol otherwise
	BaseURL  string
	APIKey   string
	Headers  map[string]string
}

const openAICompletions = "openai-completions"

// get asks the endpoint for path under /v1, built from the base address the way the
// harness builds the address of a model call, and with the headers the harness sends.
func (r *Resolver) get(ctx context.Context, ep Endpoint, path string) (any, error) {
	base := strings.TrimRight(ep.BaseURL, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, fmt.Errorf("the address is not usable")
	}
	req.Header.Set("accept", "application/json")
	if ep.Protocol == openAICompletions {
		if ep.APIKey != "" {
			req.Header.Set("authorization", "Bearer "+ep.APIKey)
		}
	} else {
		req.Header.Set("anthropic-version", "2023-06-01")
		if ep.APIKey != "" {
			req.Header.Set("x-api-key", ep.APIKey)
		}
	}
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	res, err := r.endpoints.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the endpoint did not answer")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the endpoint answered %d", res.StatusCode)
	}
	var v any
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&v); err != nil {
		return nil, fmt.Errorf("the endpoint did not answer in JSON")
	}
	return v, nil
}

// Model is one model an endpoint lists.
type Model struct {
	ID           string  `json:"id"`
	CatalogModel *string `json:"catalog_model"`
	Info         Info    `json:"info"`
}

// list asks the endpoint for its models.
func (r *Resolver) list(ctx context.Context, ep Endpoint) ([]Model, error) {
	path := "/models"
	if ep.Protocol != openAICompletions {
		path += "?limit=1000"
	}
	v, err := r.get(ctx, ep, path)
	if err != nil {
		return nil, err
	}
	entries, _ := v.([]any)
	if obj, ok := v.(map[string]any); ok {
		entries, _ = obj["data"].([]any)
	}
	models := []Model{}
	for _, e := range entries {
		obj, _ := e.(map[string]any)
		if id, _ := obj["id"].(string); id != "" {
			models = append(models, Model{ID: id, Info: parseModel(obj)})
		}
	}
	return models, nil
}

// ask gets what the endpoint says about one model: from its list, or from the model's own
// address when the list does not have it or says nothing. nil: the endpoint gave no answer.
func (r *Resolver) ask(ctx context.Context, ep Endpoint, model string) *Info {
	var answer *Info
	if ep.Protocol == openAICompletions {
		if models, err := r.list(ctx, ep); err == nil {
			answer = &Info{}
			for _, m := range models {
				if m.ID == model {
					answer = &m.Info
				}
			}
			if !answer.empty() {
				return answer
			}
		}
	}
	segs := strings.Split(model, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	if v, err := r.get(ctx, ep, "/models/"+strings.Join(segs, "/")); err == nil {
		if obj, ok := v.(map[string]any); ok {
			info := parseModel(obj)
			answer = &info
		}
	}
	return answer
}

// parseModel reads one model as an endpoint describes it. Endpoints differ, so every field
// is optional and each value is taken from the first name that carries it.
func parseModel(m map[string]any) Info {
	var info Info
	info.Limit = &Limit{
		Context: tokens(m, "max_model_len", "meta.n_ctx", "context_length", "context_window", "max_input_tokens"),
		Output:  tokens(m, "max_tokens", "max_output_tokens", "top_provider.max_completion_tokens"),
	}
	// Prices are stated in USD per token.
	if in, out := perMillion(m, "pricing.prompt"), perMillion(m, "pricing.completion"); in != nil && out != nil {
		info.Cost = &Cost{Input: *in, Output: *out, CacheRead: perMillion(m, "pricing.input_cache_read"), CacheWrite: perMillion(m, "pricing.input_cache_write")}
	}
	if name, _ := m["display_name"].(string); name != "" {
		info.Name = &name
	}
	info.ToolCall = flag(m, "chat_template_caps.supports_tools")
	info.Reasoning = flag(m, "capabilities.thinking.supported")
	info.StructuredOutput = flag(m, "capabilities.structured_outputs.supported")
	if in, ok := at(m, "architecture.input_modalities").([]any); ok {
		info.Modalities = &Modalities{}
		for _, kind := range in {
			if kind, ok := kind.(string); ok {
				info.Modalities.Input = append(info.Modalities.Input, kind)
			}
		}
	}
	info.tidy()
	return info
}

func flag(m map[string]any, path string) *bool {
	if v, ok := at(m, path).(bool); ok {
		return &v
	}
	return nil
}

// at follows a dotted path through nested objects.
func at(m map[string]any, path string) any {
	var v any = m
	for _, key := range strings.Split(path, ".") {
		obj, _ := v.(map[string]any)
		v = obj[key]
	}
	return v
}

// number reads a JSON number, or one written as a string.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

func tokens(m map[string]any, paths ...string) *int64 {
	for _, p := range paths {
		if f, ok := number(at(m, p)); ok && f >= 1 && f == math.Trunc(f) && f < 1e15 {
			n := int64(f)
			return &n
		}
	}
	return nil
}

func perMillion(m map[string]any, path string) *float64 {
	f, ok := number(at(m, path))
	if !ok || f < 0 {
		return nil
	}
	// Rounded where the multiplication leaves a binary tail, as in 0.000003 * 1e6.
	usd := math.Round(f*1e6*1e6) / 1e6
	return &usd
}
