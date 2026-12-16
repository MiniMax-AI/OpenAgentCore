package modelinfo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// known is a record as JSON with what it does not know left out.
func known(v any) string {
	b, _ := json.Marshal(v)
	var any any
	_ = json.Unmarshal(b, &any)
	b, _ = json.Marshal(strip(any))
	return string(b)
}

func strip(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if e == nil {
				delete(x, k)
			} else {
				x[k] = strip(e)
			}
		}
	case []any:
		for i := range x {
			x[i] = strip(x[i])
		}
	}
	return v
}

// Every shape an endpoint is known to describe a model in gives the same kind of record.
func TestParseModelShapes(t *testing.T) {
	for name, tc := range map[string]struct{ model, want string }{
		"a local server: max_model_len, meta.n_ctx, chat_template_caps": {
			`{"id":"Qwen4ExpForCausalLM","max_model_len":262144,"meta":{"n_ctx":262144,"n_vocab":151936},"chat_template_caps":{"supports_tools":true},"owned_by":"infernix"}`,
			`{"limit":{"context":262144},"tool_call":true}`,
		},
		"meta.n_ctx alone": {`{"id":"m","meta":{"n_ctx":8192}}`, `{"limit":{"context":8192}}`},
		"a router: context_length, top_provider, pricing per token as strings, modalities": {
			`{"id":"vendor/m","context_length":200000,"top_provider":{"max_completion_tokens":64000},
			  "pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003","input_cache_write":"0.00000375"},
			  "architecture":{"input_modalities":["text","image"]}}`,
			`{"cost":{"cache_read":0.3,"cache_write":3.75,"input":3,"output":15},"limit":{"context":200000,"output":64000},"modalities":{"input":["text","image"]}}`,
		},
		"context_window, max_output_tokens, no cache prices": {
			`{"id":"m","context_window":32768,"max_output_tokens":4096,"pricing":{"prompt":"0.0000001","completion":"0.0000004"},"architecture":{"input_modalities":["text"]}}`,
			`{"cost":{"input":0.1,"output":0.4},"limit":{"context":32768,"output":4096},"modalities":{"input":["text"]}}`,
		},
		"max_input_tokens, max_tokens, a display name and a capability tree": {
			`{"type":"model","id":"m","display_name":"Model M","max_input_tokens":1000000,"max_tokens":128000,
			  "capabilities":{"image_input":{"supported":true},"structured_outputs":{"supported":true},"thinking":{"supported":false,"types":{}}}}`,
			`{"limit":{"context":1000000,"output":128000},"name":"Model M","reasoning":false,"structured_output":true}`,
		},
		"half a price is no price": {`{"id":"m","pricing":{"prompt":"0.000003"}}`, `{}`},
		"values of the wrong kind are not values": {
			`{"id":"m","max_model_len":"lots","context_length":-1,"max_tokens":0,"pricing":{"prompt":"-1","completion":"-1"},"chat_template_caps":{"supports_tools":"yes"},"capabilities":["chat"],"architecture":"x","display_name":7}`,
			`{}`,
		},
		"nothing but a name": {`{"id":"m","object":"model"}`, `{}`},
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(tc.model), &m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := known(parseModel(m)); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
}

// endpoint is a model server that answers the given paths and records what it was asked.
type endpoint struct {
	*httptest.Server
	asked   []string
	headers http.Header
}

func newEndpoint(t *testing.T, answers map[string]string) *endpoint {
	e := &endpoint{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.asked, e.headers = append(e.asked, r.URL.RequestURI()), r.Header
		if body, ok := answers[r.URL.RequestURI()]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(e.Close)
	return e
}

// The addresses are built from the base address as a model call's is: /v1 is added unless
// the address ends in it, and the key travels in the header its protocol uses.
func TestEndpointRequests(t *testing.T) {
	ctx := context.Background()
	r := NewResolver("")

	openai := newEndpoint(t, map[string]string{
		"/v1/models": `{"object":"list","data":[{"id":"other"},{"id":"qwen","max_model_len":262144}]}`,
	})
	info := r.ask(ctx, Endpoint{Protocol: "openai-completions", BaseURL: openai.URL + "/v1/", APIKey: "sk-test", Headers: map[string]string{"x-extra": "1"}}, "qwen")
	if info == nil || known(info) != `{"limit":{"context":262144}}` {
		t.Fatalf("info from the list: %s", known(info))
	}
	if strings.Join(openai.asked, " ") != "/v1/models" || openai.headers.Get("Authorization") != "Bearer sk-test" || openai.headers.Get("x-extra") != "1" || openai.headers.Get("x-api-key") != "" {
		t.Fatalf("asked %v with %v", openai.asked, openai.headers)
	}

	// A list that does not have the model, or says nothing of it: the model's own address.
	own := newEndpoint(t, map[string]string{
		"/v1/models":          `{"data":[{"id":"org/qwen"}]}`,
		"/v1/models/org/qwen": `{"id":"org/qwen","context_length":4096}`,
	})
	info = r.ask(ctx, Endpoint{Protocol: "openai-completions", BaseURL: own.URL}, "org/qwen")
	if info == nil || known(info) != `{"limit":{"context":4096}}` || strings.Join(own.asked, " ") != "/v1/models /v1/models/org/qwen" {
		t.Fatalf("info %s after asking %v", known(info), own.asked)
	}
	if own.headers.Get("Authorization") != "" {
		t.Fatalf("a config without a key sent %q", own.headers.Get("Authorization"))
	}

	messages := newEndpoint(t, map[string]string{
		"/base/v1/models/big":        `{"id":"big","max_input_tokens":200000,"max_tokens":64000}`,
		"/base/v1/models?limit=1000": `{"data":[{"id":"big","max_input_tokens":200000},{"id":"small"}],"has_more":false}`,
	})
	ep := Endpoint{Protocol: "anthropic-messages", BaseURL: messages.URL + "/base", APIKey: "key-1"}
	info = r.ask(ctx, ep, "big")
	if info == nil || known(info) != `{"limit":{"context":200000,"output":64000}}` || strings.Join(messages.asked, " ") != "/base/v1/models/big" {
		t.Fatalf("info %s after asking %v", known(info), messages.asked)
	}
	if messages.headers.Get("x-api-key") != "key-1" || messages.headers.Get("anthropic-version") != "2023-06-01" || messages.headers.Get("Authorization") != "" {
		t.Fatalf("headers %v", messages.headers)
	}
	models, err := r.Discover(ctx, ep)
	if err != nil || known(models) != `[{"id":"big","info":{"limit":{"context":200000},"source":{"limit.context":"endpoint"}}},{"id":"small","info":{}}]` {
		t.Fatalf("discovered %s, %v", known(models), err)
	}

	// An endpoint that is not there gives no answer, which is not the same as an empty one.
	gone := newEndpoint(t, nil)
	gone.Close()
	if info := r.ask(ctx, Endpoint{Protocol: "openai-completions", BaseURL: gone.URL}, "m"); info != nil {
		t.Fatalf("an endpoint that is down answered %s", known(info))
	}
	if _, err := r.Discover(ctx, Endpoint{Protocol: "openai-completions", BaseURL: gone.URL, APIKey: "sk-secret"}); err == nil || strings.Contains(err.Error(), "sk-secret") {
		t.Fatalf("discover on an endpoint that is down: %v", err)
	}
}

// An endpoint that redirects is not followed: the key would go to an address nobody entered.
func TestEndpointRedirectIsNotFollowed(t *testing.T) {
	var reached atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		_, _ = w.Write([]byte(`{"data":[{"id":"m","max_model_len":1}]}`))
	}))
	defer elsewhere.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirecting.Close()
	if info := NewResolver("").ask(context.Background(), Endpoint{Protocol: "openai-completions", BaseURL: redirecting.URL, APIKey: "k"}, "m"); info != nil || reached.Load() {
		t.Fatalf("followed a redirect: %s", known(info))
	}
}

// testdata/catalog.json is entries of the public catalog as it publishes them, cut down to
// a few providers: one model under its vendor and under hosts that state other limits,
// prices and modalities for it, a vendor the catalog gives no API address for, and two
// providers at one address.
func testCatalog(t *testing.T) *catalogIndex {
	f, err := os.Open("testdata/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := parseCatalog(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const qwenFacts = `"attachment":true,"description":"Qwen 4 small MoE (35B total, 3B active) with vision, tool calling and reasoning","family":"qwen","interleaved":{"field":"reasoning_content"},` +
	`"modalities":{"input":["text","image","video"],"output":["text"]},"name":"Qwen4 35B-A3B","open_weights":true,"reasoning":true,` +
	`"reasoning_options":[{"type":"effort","values":["none","low","high","xhigh"]},{"max":262144,"min":1,"type":"budget_tokens"}],"release_date":"2026-12-04","structured_output":true,"temperature":true,"tool_call":true`

func TestCatalogResolve(t *testing.T) {
	c := testCatalog(t)
	vendor, paid := "alibaba/qwen4-35b-a3b", "minimax/MiniMax-M2"
	for name, tc := range map[string]struct {
		baseURL, model string
		named          *string
		want           string
	}{
		"a model of one's own under a name the catalog does not have: nothing": {
			"http://10.0.0.5:8000/v1", "Qwen4ExpForCausalLM", nil, `{}`,
		},
		"the same, said to be a catalog model: what the model is, and no limit or price of anybody's deployment": {
			"http://10.0.0.5:8000/v1", "Qwen4ExpForCausalLM", &vendor, `{` + qwenFacts + `}`,
		},
		"served under the vendor's name for it, whatever the case or the prefix: the vendor's model": {
			"http://gpu.internal.example/v1", "Qwen/Qwen4-35B-A3B", nil, `{"attachment":true,"catalog_model":"alibaba/qwen4-35b-a3b",` + strings.TrimPrefix(qwenFacts, `"attachment":true,`) + `}`,
		},
		"at the vendor's own API: its limits and prices too": {
			"https://dashscope-intl.aliyuncs.com/compatible-mode/v1", "qwen4-35b-a3b", nil,
			`{"attachment":true,"catalog_model":"alibaba/qwen4-35b-a3b","cost":{"cache_read":0.003,"cache_write":0.075,"input":0.06,"output":0.36},"description":"Qwen 4 small MoE (35B total, 3B active) with vision, tool calling and reasoning","family":"qwen","interleaved":{"field":"reasoning_content"},` +
				`"limit":{"context":1000000,"input":991808,"output":262144},"modalities":{"input":["text","image","video"],"output":["text"]},"name":"Qwen4 35B-A3B","open_weights":true,"reasoning":true,` +
				`"reasoning_options":[{"type":"effort","values":["none","low","high","xhigh"]},{"max":262144,"min":1,"type":"budget_tokens"}],"release_date":"2026-12-04","structured_output":true,"temperature":true,"tool_call":true}`,
		},
		"at a host that serves it: that host's entry, with that host's limits and prices": {
			"https://openrouter.ai/api/v1", "qwen/qwen4-35b-a3b", nil, `"catalog_model":"openrouter/qwen/qwen4-35b-a3b","cost":{"cache_read":0.0012,"input":0.024,"output":0.144}|"limit":{"context":1048576,"output":65536}`,
		},
		"at a host that serves it, said to be the vendor's model: the vendor's facts, the host's limits and prices": {
			"https://openrouter.ai/api/v1", "qwen/qwen4-35b-a3b", &vendor, `"cost":{"cache_read":0.0012,"input":0.024,"output":0.144}|"limit":{"context":1048576,"output":65536}|"name":"Qwen4 35B-A3B"|"modalities":{"input":["text","image","video"],"output":["text"]}`,
		},
		"a vendor whose API address the catalog does not give, at an address on the domain of its documentation: its limits and prices": {
			"https://api.anthropic.com", "claude-haiku-4-5", nil,
			`{"attachment":true,"catalog_model":"anthropic/claude-haiku-4-5","cost":{"cache_read":0.1,"cache_write":1.25,"input":1,"output":5},"description":"Fast Claude lane for lightweight agents, office tasks, and responsive chat","family":"claude-haiku","knowledge":"2025-02-28",` +
				`"limit":{"context":200000,"output":64000},"modalities":{"input":["text","image","pdf"],"output":["text"]},"name":"Claude Haiku 4.5 (latest)","open_weights":false,"reasoning":true,"reasoning_options":[{"type":"toggle"},{"min":1024,"type":"budget_tokens"}],` +
				`"release_date":"2025-10-15","structured_output":true,"temperature":true,"tool_call":true}`,
		},
		"the same model at a host that is not the vendor's: what the model is, no limit and no price": {
			"https://llm.example.com/v1", "claude-haiku-4-5", nil,
			`{"attachment":true,"catalog_model":"anthropic/claude-haiku-4-5","description":"Fast Claude lane for lightweight agents, office tasks, and responsive chat","family":"claude-haiku","knowledge":"2025-02-28",` +
				`"modalities":{"input":["text","image","pdf"],"output":["text"]},"name":"Claude Haiku 4.5 (latest)","open_weights":false,"reasoning":true,"reasoning_options":[{"type":"toggle"},{"min":1024,"type":"budget_tokens"}],` +
				`"release_date":"2025-10-15","structured_output":true,"temperature":true,"tool_call":true}`,
		},
		"a provider documented on a site it shares is not the provider of another domain": {
			"https://ai-gateway.vercel.sh/v1", "callstack/apex", nil, `{}`,
		},
		"nor is one documented in a package registry": {
			"https://api.qvac.example.org/v1", "qwen3.5-4b", nil, `{}`,
		},
		"nor one documented on its owner's site, at an API on a domain of its own": {
			"https://aiplatform.googleapis.com/v1", "gemini-3.8-flash", nil, `{}`,
		},
		"an address on the domain of the documentation is that provider's": {
			"https://models.github.com/v1", "callstack/apex", nil, `"catalog_model":"vercel/callstack/apex"|"cost":{"cache_read":0.2,"input":0.5,"output":3}|"limit":{"context":262144,"output":131072}`,
		},
		"two providers at one address: what both say, and not the price they differ on": {
			"https://api.minimax.io/anthropic", "MiniMax-M2", nil,
			`{"attachment":false,"family":"minimax-m","limit":{"context":204800,"output":131072},"modalities":{"input":["text"],"output":["text"]},"name":"MiniMax-M2","open_weights":true,"reasoning":true,"release_date":"2025-10-27","status":"deprecated","temperature":true,"tool_call":true}`,
		},
		"the same, said to be one of the two: that one's facts, limits and prices": {
			"https://api.minimax.io/anthropic", "MiniMax-M2", &paid, `"cost":{"input":0.3,"output":1.2}|"limit":{"context":204800,"output":131072}|"name":"MiniMax-M2"`,
		},
		"an IP address is nobody's API, whatever the catalog lists there": {
			"http://127.0.0.1:1234/v1", "openai/gpt-oss-20b", nil, `{}`,
		},
	} {
		// Lookups share the catalog's entries: asked together, they give the same.
		asked := make(chan string)
		for range 4 {
			go func() { asked <- known(c.resolve(tc.baseURL, tc.model, tc.named)) }()
		}
		got := <-asked
		for range 3 {
			if again := <-asked; again != got {
				t.Errorf("%s: %s, and asked at the same time %s", name, got, again)
			}
		}
		for _, part := range strings.Split(tc.want, "|") {
			if strings.HasPrefix(tc.want, "{") && got != tc.want || !strings.Contains(got, part) {
				t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
				break
			}
		}
	}
	if got := known(c.search("qwen4 35B", 3)); got != `[{"id":"alibaba/qwen4-35b-a3b","name":"Qwen4 35B-A3B"},{"id":"alibaba-cn/qwen4-35b-a3b","name":"Qwen4 35B-A3B"},{"id":"novita-ai/qwen/qwen4-35b-a3b","name":"Qwen4 35B-A3B"}]` {
		t.Errorf("search: %s", got)
	}
	if got := c.search("no such model", 20); len(got) != 0 {
		t.Errorf("search for nothing: %v", got)
	}
}

// What the administrator set stays; the endpoint comes before the catalog; a source that
// answers again replaces what it said before and nothing else.
func TestFillOrder(t *testing.T) {
	var info Info
	if err := info.Set(json.RawMessage(`{"limit":{"context":111},"cost":{"input":9,"output":9},"name":"Mine"}`)); err != nil {
		t.Fatal(err)
	}
	var endpoint, catalog Info
	_ = json.Unmarshal([]byte(`{"limit":{"context":222,"output":22},"tool_call":true}`), &endpoint)
	_ = json.Unmarshal([]byte(`{"catalog_model":"v/m","name":"Theirs","family":"f","reasoning":true,"modalities":{"input":["text","image"],"output":["text"]},"limit":{"context":333,"output":33},"cost":{"input":1,"output":2}}`), &catalog)
	info.Fill(catalog, FromCatalog)
	info.Fill(endpoint, FromEndpoint)
	want := `{"catalog_model":"v/m","cost":{"input":9,"output":9},"family":"f","limit":{"context":111,"output":22},"modalities":{"input":["text","image"],"output":["text"]},"name":"Mine","reasoning":true,` +
		`"source":{"catalog_model":"catalog","cost":"manual","family":"catalog","limit.context":"manual","limit.output":"endpoint","modalities.input":"catalog","modalities.output":"catalog","name":"manual","reasoning":"catalog","tool_call":"endpoint"},"tool_call":true}`
	if got := known(info); got != want {
		t.Fatalf("filled:\n got %s\nwant %s", got, want)
	}

	// The endpoint stops stating the output limit: the catalog's is taken. A null clears
	// what was set by hand, and the next answer fills it.
	_ = json.Unmarshal([]byte(`{"tool_call":true}`), &endpoint)
	endpoint.Limit = nil
	info.Fill(endpoint, FromEndpoint)
	if err := info.Set(json.RawMessage(`{"limit":{"context":null},"cost":null,"name":null,"modalities":{"input":["text"]}}`)); err != nil {
		t.Fatal(err)
	}
	info.Fill(catalog, FromCatalog)
	want = `{"catalog_model":"v/m","cost":{"input":1,"output":2},"family":"f","limit":{"context":333,"output":33},"modalities":{"input":["text"],"output":["text"]},"name":"Theirs","reasoning":true,` +
		`"source":{"catalog_model":"catalog","cost":"catalog","family":"catalog","limit.context":"catalog","limit.output":"catalog","modalities.input":"manual","modalities.output":"catalog","name":"catalog","reasoning":"catalog","tool_call":"endpoint"},"tool_call":true}`
	if got := known(info); got != want {
		t.Fatalf("refilled:\n got %s\nwant %s", got, want)
	}

	info.DropPulled()
	if got := known(info); got != `{"modalities":{"input":["text"]},"source":{"modalities.input":"manual"}}` {
		t.Fatalf("after dropping what was pulled: %s", got)
	}
	if err := info.Set(json.RawMessage(`null`)); err != nil || known(info) != `{}` {
		t.Fatalf("after clearing everything: %s, %v", known(info), err)
	}

	for _, bad := range []string{
		`{"limit":{"context":0}}`, `{"limit":{"context":1.5}}`, `{"limit":{"window":1}}`, `{"limit":7}`, `7`,
		`{"cost":{"input":3}}`, `{"cost":{"input":3,"output":-1}}`,
		`{"tool_call":"yes"}`, `{"vision":true}`, `{"modalities":{"input":"image"}}`, `{"catalog_model":"no-provider"}`, `{"reasoning_options":[{"values":["low"]}]}`,
	} {
		if err := new(Info).Set(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestCostUSD(t *testing.T) {
	read, write, reasoning := 0.3, 3.75, 100.0
	with := &Cost{Input: 3, Output: 15, CacheRead: &read, CacheWrite: &write, Reasoning: &reasoning}
	if got := with.USD(1_000_000, 100_000, 2_000_000, 400_000); got != 3+1.5+0.6+1.5 {
		t.Fatalf("with cache prices: %v", got)
	}
	// Cache tokens without a price of their own cost what input costs.
	if got := (&Cost{Input: 3, Output: 15}).USD(1_000_000, 100_000, 2_000_000, 400_000); got != 3+1.5+6+1.2 {
		t.Fatalf("without cache prices: %v", got)
	}
}

// The catalog is downloaded once and kept; a download that fails or is slow leaves the
// caller without a catalog instead of waiting, and is not tried again at once.
func TestCatalogDownload(t *testing.T) {
	fixture, err := os.ReadFile("testdata/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	var slow atomic.Bool
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if slow.Load() {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	model := newEndpoint(t, map[string]string{"/v1/models": `{"data":[{"id":"Qwen/Qwen4-35B-A3B","max_model_len":262144}]}`})
	ep := Endpoint{Protocol: "openai-completions", BaseURL: model.URL}

	r := NewResolver(srv.URL)
	for range 3 {
		if _, found := r.Pull(context.Background(), ep, "Qwen/Qwen4-35B-A3B", nil); found == nil || found.CatalogModel == nil || *found.CatalogModel != "alibaba/qwen4-35b-a3b" || found.Cost != nil {
			t.Fatalf("from the catalog: %s", known(found))
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("downloaded %d times", hits.Load())
	}
	models, err := r.Discover(context.Background(), ep)
	if err != nil || len(models) != 1 || *models[0].CatalogModel != "alibaba/qwen4-35b-a3b" || *models[0].Info.Limit.Context != 262144 || models[0].Info.Cost != nil ||
		models[0].Info.Source["limit.context"] != FromEndpoint || models[0].Info.Source["name"] != FromCatalog || *models[0].Info.Name != "Qwen4 35B-A3B" {
		t.Fatalf("discovered %s, %v", known(models), err)
	}
	if got := r.Search(context.Background(), "haiku", 20); len(got) != 1 || got[0].ID != "anthropic/claude-haiku-4-5" {
		t.Fatalf("search: %v", got)
	}

	status.Store(http.StatusBadGateway)
	hits.Store(0)
	failing := NewResolver(srv.URL)
	for range 2 {
		if _, found := failing.Pull(context.Background(), ep, "Qwen/Qwen4-35B-A3B", nil); found != nil {
			t.Fatalf("a catalog that fails gave %s", known(found))
		}
	}
	if hits.Load() != 1 || len(failing.Search(context.Background(), "haiku", 20)) != 0 {
		t.Fatalf("a failed download was tried %d times in a row", hits.Load())
	}

	slow.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, found := NewResolver(srv.URL).Pull(ctx, ep, "Qwen/Qwen4-35B-A3B", nil); found != nil || time.Since(began) > 2*time.Second {
		t.Fatalf("a slow catalog: %s after %v", known(found), time.Since(began))
	}
}
