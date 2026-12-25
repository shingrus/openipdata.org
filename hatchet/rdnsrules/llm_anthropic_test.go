package rdnsrules

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAnthropicKey = "sk-ant-secret-key"

func TestParseModels(t *testing.T) {
	for list, want := range map[string][3]string{
		"":                                 {DefaultModel, DefaultSecondModel, ""},
		"   ":                              {DefaultModel, DefaultSecondModel, ""},
		"a,b":                              {"a", "b", ""},
		" a , b , c ":                      {"a", "b", "c"},
		"a,b,a":                            {"a", "b", ""}, // a fallback equal to the first is none
		"a,b,b":                            {"a", "b", "b"},
		"claude-sonnet-5-6,openai/x,v/y":   {"claude-sonnet-5-6", "openai/x", "v/y"},
		"openai/gpt-6.1-terra,claude-opus": {"openai/gpt-6.1-terra", "claude-opus", ""},
	} {
		f, s, fb, ok := parseModels(list)
		if !ok || [3]string{f, s, fb} != want {
			t.Errorf("%q: %q %q %q ok=%v", list, f, s, fb, ok)
		}
	}
	for _, list := range []string{"a", "a,b,c,d", "a,", ",b", "a,,c", "a,b,", "a,a", "a, a ,c"} {
		f, s, fb, ok := parseModels(list)
		if ok || f != DefaultModel || s != DefaultSecondModel || fb != "" {
			t.Errorf("%q: %q %q %q ok=%v", list, f, s, fb, ok)
		}
	}
	if DefaultModelsList != "claude-sonnet-5-6,claude-opus-5-6" {
		t.Fatal(DefaultModelsList)
	}
}

type recordingClient struct{ models []string }

func (c *recordingClient) chat(_ context.Context, model, _ string) (chatResult, *apiError) {
	c.models = append(c.models, model)
	return chatResult{}, nil
}
func (c *recordingClient) keyRemaining(context.Context) (*float64, *apiError) {
	c.models = append(c.models, "key")
	return nil, nil
}

func TestModelsAreRoutedByTheirName(t *testing.T) {
	or, an := &recordingClient{}, &recordingClient{}
	r := llmRouter{openRouter: or, anthropic: an, first: "claude-sonnet-5-6"}
	for _, m := range []string{"claude-sonnet-5-6", "openai/gpt-6.1-terra", "anthropic/claude-haiku-5.5", "claude-opus-5-6"} {
		r.chat(context.Background(), m, "p")
	}
	r.keyRemaining(context.Background())
	r.first = "openai/gpt-6.1-terra"
	r.keyRemaining(context.Background())
	if !slices.Equal(an.models, []string{"claude-sonnet-5-6", "claude-opus-5-6", "key"}) ||
		!slices.Equal(or.models, []string{"openai/gpt-6.1-terra", "anthropic/claude-haiku-5.5", "key"}) {
		t.Fatalf("anthropic %v openrouter %v", an.models, or.models)
	}
}

func TestProposeCodesSkipsWithoutTheKeysTheListNeeds(t *testing.T) {
	for name, tc := range map[string]struct {
		p    Pipeline
		want string
	}{
		"default, no key":      {Pipeline{OpenRouterKey: "sk-or"}, "no ANTHROPIC_API_KEY"},
		"openrouter, no key":   {Pipeline{LLMModels: "a/x,a/y", AnthropicKey: "sk-ant"}, "no OPENROUTER_API_KEY"},
		"mixed, second":        {Pipeline{LLMModels: "claude-x,a/y", AnthropicKey: "sk-ant"}, "no OPENROUTER_API_KEY"},
		"mixed, fallback":      {Pipeline{LLMModels: "a/x,a/y,claude-x", OpenRouterKey: "sk-or"}, "no ANTHROPIC_API_KEY"},
		"mixed, neither":       {Pipeline{LLMModels: "claude-x,a/y"}, "no ANTHROPIC_API_KEY, OPENROUTER_API_KEY"},
		"invalid list, no key": {Pipeline{LLMModels: "a/x", OpenRouterKey: "sk-or"}, "no ANTHROPIC_API_KEY"},
	} {
		var lines []string
		tc.p.Progress = func(s string) { lines = append(lines, s) }
		out, err := tc.p.ProposeCodes(context.Background(), ProposeOptions{})
		if err != nil || out.Skipped != "no key" {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
		log := strings.Join(lines, "\n")
		if !strings.HasSuffix(log, "skipped, "+tc.want) || strings.Contains(log, "sk-") {
			t.Errorf("%s: %q", name, log)
		}
		if wantLines := 1 + strings.Count(name, "invalid"); len(lines) != wantLines {
			t.Errorf("%s: %d lines", name, len(lines))
		}
	}
	// The keys the list needs are enough: the run goes on to Postgres.
	p := Pipeline{AnthropicKey: "sk-ant"}
	if _, err := p.ProposeCodes(context.Background(), ProposeOptions{}); err == nil {
		t.Fatal("want the PGSQL error")
	}
}

func message(stop string, content ...map[string]string) string {
	b, _ := json.Marshal(map[string]any{"type": "message", "content": content, "stop_reason": stop,
		"usage": map[string]int{"input_tokens": 1000, "output_tokens": 500}})
	return string(b)
}

func textBlock(s string) map[string]string { return map[string]string{"type": "text", "text": s} }

func fakeAnthropic(url string) *anthropic {
	return &anthropic{base: url, key: testAnthropicKey, http: http.DefaultClient, backoff: time.Millisecond}
}

// anthropicServer answers every request with one status and body and records the requests.
type anthropicServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	checks []string // model checks: answered here, not passed to answer
	header http.Header
	path   string
}

func newAnthropicServer(answer func(n int) (int, string)) *anthropicServer {
	s := &anthropicServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		if isCheck(raw) {
			s.checks = append(s.checks, string(raw))
			s.mu.Unlock()
			io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
			return
		}
		s.bodies = append(s.bodies, string(raw))
		s.header, s.path = r.Header.Clone(), r.Method+" "+r.URL.Path
		n := len(s.bodies)
		s.mu.Unlock()
		status, body := answer(n)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	return s
}

func isCheck(body []byte) bool {
	var req struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	return json.Unmarshal(body, &req) == nil && len(req.Messages) == 1 && req.Messages[0].Content == checkPrompt
}

func TestAnthropicRequestAndResponse(t *testing.T) {
	srv := newAnthropicServer(func(int) (int, string) {
		return 200, message("end_turn", map[string]string{"type": "thinking", "thinking": "hidden", "text": "no"},
			textBlock(`{"a":`), textBlock(`1}`))
	})
	defer srv.Close()
	res, aerr := fakeAnthropic(srv.URL).chat(context.Background(), "claude-sonnet-5-6", "hello")
	if aerr != nil || res.Content != `{"a":1}` || res.FinishReason != "stop" || res.TokensIn != 1000 || res.TokensOut != 500 || res.Cost != 0.007 {
		t.Fatalf("%+v %v", res, aerr)
	}
	h := srv.header
	if srv.path != "POST /v1/messages" || h.Get("x-api-key") != testAnthropicKey || h.Get("anthropic-version") != "2026-10-21" ||
		h.Get("content-type") != "application/json" || h.Get("Authorization") != "" {
		t.Fatalf("%s %v", srv.path, h)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(srv.bodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	// Nothing else is sent: no thinking, sampling setting, tool_choice or prefill.
	if !slices.Equal(sortedKeys(body), []string{"max_tokens", "messages", "model", "output_config"}) {
		t.Fatalf("fields: %v", sortedKeys(body))
	}
	msgs := body["messages"].([]any)
	m := msgs[0].(map[string]any)
	if body["model"] != "claude-sonnet-5-6" || body["max_tokens"] != float64(16000) || len(msgs) != 1 || m["role"] != "user" || m["content"] != "hello" ||
		body["output_config"].(map[string]any)["effort"] != "low" {
		t.Fatalf("body: %v", body)
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		content string
		finish  string
		kind    apiKind
	}{
		"end_turn":          {message("end_turn", textBlock("x")), "x", "stop", 0},
		"max_tokens":        {message("max_tokens", textBlock("{")), "{", "length", 0},
		"max_tokens, empty": {message("max_tokens"), "", "length", apiOther},
		"refusal":           {message("refusal", textBlock("secret text")), "", "refusal", apiBlocked},
		"thinking only":     {message("end_turn", map[string]string{"type": "thinking"}), "", "stop", apiOther},
		"not JSON":          {"<html>", "", "", apiOther},
	} {
		srv := newAnthropicServer(func(int) (int, string) { return 200, tc.body })
		res, aerr := fakeAnthropic(srv.URL).chat(context.Background(), "claude-sonnet-5-6", "p")
		srv.Close()
		var kind apiKind
		if aerr != nil {
			kind = aerr.Kind
			if strings.Contains(aerr.Reason, "secret") {
				t.Errorf("%s: %q", name, aerr.Reason)
			}
		}
		if kind != tc.kind || res.Content != tc.content || res.FinishReason != tc.finish {
			t.Errorf("%s: %+v %v", name, res, aerr)
		}
	}
}

func TestAnthropicCostOfAnUnknownModelIsZeroAndLoggedOnce(t *testing.T) {
	srv := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock("x")) })
	defer srv.Close()
	c := fakeAnthropic(srv.URL)
	var lines []string
	c.log = func(s string) { lines = append(lines, s) }
	for range 2 {
		if res, aerr := c.chat(context.Background(), "claude-new", "p"); aerr != nil || res.Cost != 0 {
			t.Fatalf("%+v %v", res, aerr)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%v", lines)
	}
	for model, want := range map[string]float64{"claude-sonnet-5-6": 12, "claude-opus-5-6": 24, "claude-haiku-5-5": 0.6} {
		if got := c.cost(model, 1e6, 1e6); got < want-1e-9 || got > want+1e-9 {
			t.Errorf("%s: %v", model, got)
		}
	}
}

func TestClassifyAnthropicErrors(t *testing.T) {
	body := func(typ, msg, code string) []byte {
		b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg + " " + testAnthropicKey,
			"details": map[string]string{"error_code": code}}})
		return b
	}
	h := http.Header{}
	hRA := http.Header{"Retry-After": []string{"3"}}
	hLong := http.Header{"Retry-After": []string{"3600"}}
	for name, tc := range map[string]struct {
		status int
		hdr    http.Header
		body   []byte
		want   apiKind
		ra     time.Duration
	}{
		"401":          {401, h, body("authentication_error", "bad", ""), apiAuth, 0},
		"402":          {402, h, nil, apiStopCredit, 0},
		"billing":      {400, h, body("billing_error", "x", ""), apiStopCredit, 0},
		"low balance":  {400, h, body("invalid_request_error", "Your credit balance is too low to access the API.", ""), apiStopCredit, 0},
		"spend limit":  {429, hRA, body("rate_limit_error", "x", "enforced_spend_limit_reached"), apiStopCredit, 0},
		"403":          {403, h, body("permission_error", "x", ""), apiStopModel, 0},
		"408":          {408, h, nil, apiTemporary, 0},
		"429":          {429, hRA, body("rate_limit_error", "x", ""), apiTemporary, 3 * time.Second},
		"429, capped":  {429, hLong, nil, apiTemporary, maxRetryAfter},
		"500":          {500, h, body("api_error", "x", ""), apiTemporary, 0},
		"529":          {529, hRA, body("overloaded_error", "x", ""), apiTemporary, 3 * time.Second},
		"400":          {400, h, body("invalid_request_error", "max_tokens: Field required", ""), apiOther, 0},
		"404":          {404, h, body("not_found_error", "x", ""), apiStopModel, 0},
		"413, no JSON": {413, h, []byte("<html>"), apiOther, 0},
	} {
		kind, ra, reason := classifyAnthropic(tc.status, tc.hdr, tc.body)
		if kind != tc.want || ra != tc.ra || reason == "" || strings.Contains(reason, "sk-") || strings.Contains(reason, "Field") {
			t.Errorf("%s: kind %d wait %v reason %q", name, kind, ra, reason)
		}
	}
}

func TestAnthropicRetriesTemporaryFailuresOnly(t *testing.T) {
	for status, want := range map[int]int{529: maxAttempts, 400: 1} {
		srv := newAnthropicServer(func(int) (int, string) { return status, `{"type":"error","error":{"type":"x","message":"m"}}` })
		_, aerr := fakeAnthropic(srv.URL).chat(context.Background(), "claude-sonnet-5-6", "p")
		srv.Close()
		if aerr == nil || len(srv.bodies) != want {
			t.Errorf("%d: %v after %d requests", status, aerr, len(srv.bodies))
		}
	}
}

// anthropicRun is a run whose first model is at Anthropic.
func anthropicRun(t *testing.T, store *fakeStore, url string) *proposeRun {
	g := testGeoIndex(t)
	return &proposeRun{store: store, api: llmRouter{first: DefaultModel, anthropic: fakeAnthropic(url)},
		model: DefaultModel, second: DefaultSecondModel, parallel: 1,
		loadGeo: func(context.Context) (*geoIndex, error) { return g, nil }}
}

// The twin of the OpenRouter privacy check: what goes to Anthropic holds name patterns only,
// and the key is only in its header.
func TestAnthropicRequestCarriesPatternsOnly(t *testing.T) {
	store := newFakeStore()
	srv := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock(terraAnswer(terraRegex))) })
	defer srv.Close()
	out, err := anthropicRun(t, store, srv.URL).execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
	if err != nil || out.Accepted != 1 || out.Requests != 1 || out.KeyRemainingUSD != nil || out.CostUSD != 0.007 {
		t.Fatalf("%+v %v", out, err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "key_remaining_usd") {
		t.Fatalf("%s", b)
	}
	sent := srv.bodies[0]
	if strings.Contains(sent, "198.51.100") || strings.Contains(sent, "r1.fnt.carrier.net") || strings.Contains(sent, testAnthropicKey) ||
		!strings.Contains(sent, "r0.fnt.carrier.net") {
		t.Fatalf("body:\n%s", sent)
	}
}

func TestAnthropicCreditStopEndsTheRunCleanly(t *testing.T) {
	store := newFakeStore()
	srv := newAnthropicServer(func(n int) (int, string) {
		if n == 1 {
			return 200, message("end_turn", textBlock(noCityAnswer))
		}
		return 400, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`
	})
	defer srv.Close()
	run := anthropicRun(t, store, srv.URL)
	var lines []string
	run.progress = func(s string) { lines = append(lines, s) }
	run.fallback = "claude-haiku-5-5"
	infos := map[string]*domainInfo{}
	for _, d := range []string{"a.net", "b.net", "c.net"} {
		infos[d] = domainWith(d, "", "a.x", "b.y", "c.z", "d.w", "e.v")
	}
	out, err := run.execute(context.Background(), infos, ProposeOptions{})
	// a.net: no city, then the fallback request meets the stop.
	if err != nil || out.Stopped != stopCredit || out.NoCity != 1 || out.StoppedDomains != 1 || out.Errors != 0 || len(srv.bodies) != 2 {
		t.Fatalf("%+v %v after %d", out, err, len(srv.bodies))
	}
	if !strings.Contains(strings.Join(lines, "\n"), "Anthropic credit limit reached") {
		t.Fatalf("%v", lines)
	}
}

func TestAnthropicRefusalIsABlockedVerdict(t *testing.T) {
	store := newFakeStore()
	srv := newAnthropicServer(func(int) (int, string) { return 200, message("refusal", textBlock(terraAnswer(terraRegex))) })
	defer srv.Close()
	out, err := anthropicRun(t, store, srv.URL).execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
	if err != nil || out.Blocked != 1 || out.Accepted != 0 || len(store.llmRule) != 0 || out.CostUSD != 0.007 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestAnthropicInvalidKeyFails(t *testing.T) {
	srv := newAnthropicServer(func(int) (int, string) {
		return 401, `{"type":"error","error":{"type":"authentication_error","message":"bad ` + testAnthropicKey + `"}}`
	})
	defer srv.Close()
	_, err := anthropicRun(t, newFakeStore(), srv.URL).execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
	if err != ErrInvalidAnthropicKey || strings.Contains(err.Error(), "sk-") {
		t.Fatalf("err = %v", err)
	}
}

// Anthropic first, OpenRouter second opinion.
func TestMixedVendorsSecondOpinion(t *testing.T) {
	first := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock(terraAnswer(terraRegex))) })
	defer first.Close()
	api := &fakeAPI{chat: func(model, prompt string, n int) (int, string) {
		return 200, completion(`{"tokens": {"fnt": {"country": "DE", "region": "Hesse", "city": "Frankfurt am Main"}}}`, 0.001)
	}}
	second := api.server()
	defer second.Close()
	store := newFakeStore()
	pattern := extractionPattern("carrier.net", extraction{label: 1, token: 1, dictionary: "iata"})
	store.rules["carrier.net"] = []llmRuleRow{{Rank: 1, Version: "v1", Status: "candidate", Origin: "learned", Pattern: pattern,
		Dictionary: "iata", Codes: map[string]Code{}, Places: map[string][2]string{"fnt": {"US", "Flint"}, "ams": {"NL", "Amsterdam"}, "muc": {"DE", "Munich"}}}}
	run := anthropicRun(t, store, first.URL)
	run.api = llmRouter{first: DefaultModel, anthropic: fakeAnthropic(first.URL), openRouter: fakeClient(second.URL)}
	run.second = "openai/gpt-6-luna"
	out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
	if err != nil || out.Accepted != 1 || out.Disagreements != 1 || out.Overrides != 1 || out.Requests != 2 || out.CostUSD != 0.008 {
		t.Fatalf("%+v %v", out, err)
	}
	if len(first.bodies) != 1 || api.chats != 1 || strings.Contains(api.prompts[0], "198.51.100") {
		t.Fatalf("anthropic %d openrouter %d", len(first.bodies), api.chats)
	}
}
