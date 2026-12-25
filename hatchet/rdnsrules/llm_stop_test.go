package rdnsrules

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// modelsServer is an Anthropic that answers by model, the model checks too.
func modelsServer(answer func(model string, check bool) (int, string)) (*httptest.Server, *[]string) {
	var bodies []string
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw)) // the tests' runs are sequential
		var req struct{ Model string }
		_ = json.Unmarshal(raw, &req)
		status, body := answer(req.Model, isCheck(raw))
		w.WriteHeader(status)
		io.WriteString(w, body)
	})), &bodies
}

func anthropicError(typ string) string {
	return `{"type":"error","error":{"type":"` + typ + `","message":"m ` + testAnthropicKey + `"}}`
}

// flintStore holds a learned rule that reads fnt as Flint, so carrier.net needs a second opinion.
func flintStore() *fakeStore {
	store := newFakeStore()
	pattern := extractionPattern("carrier.net", extraction{label: 1, token: 1, dictionary: "iata"})
	store.rules["carrier.net"] = []llmRuleRow{{Rank: 1, Version: "v1", Status: "candidate", Origin: "learned", Pattern: pattern,
		Dictionary: "iata", Codes: map[string]Code{}, Places: map[string][2]string{"fnt": {"US", "Flint"}, "ams": {"NL", "Amsterdam"}, "muc": {"DE", "Munich"}}}}
	return store
}

func smallPack() map[string]*domainInfo {
	return map[string]*domainInfo{"a.de": domainWith("a.de", "DE", "r7.muc", "r8.ber"), "b.de": domainWith("b.de", "DE", "r9.par")}
}

func TestAnthropicUnusableModelStopsTheRun(t *testing.T) {
	for _, status := range []int{403, 404} {
		store := newFakeStore()
		srv := newAnthropicServer(func(int) (int, string) { return status, anthropicError("permission_error") })
		run := anthropicRun(t, store, srv.URL)
		run.fallback = "claude-haiku-5-5"
		var lines []string
		run.progress = func(s string) { lines = append(lines, s) }
		out, err := run.execute(context.Background(), smallPack(), ProposeOptions{})
		srv.Close()
		// One pack request: not split, no fallback, nothing retired.
		if err != nil || out.Stopped != stopModel || out.Requests != 1 || len(srv.bodies) != 1 || out.StoppedDomains != 2 ||
			out.Errors != 0 || out.Blocked != 0 || out.Incomplete != 2 {
			t.Fatalf("%d: %+v %v after %d", status, out, err, len(srv.bodies))
		}
		for _, a := range store.answers {
			if a.Status != statusIncomplete || a.Verdict != verdictStopped {
				t.Fatalf("%+v", a)
			}
		}
		log := strings.Join(lines, "\n")
		if strings.Count(log, "the first model cannot be used") != 1 || !strings.Contains(log, map[int]string{403: "HTTP 403", 404: "HTTP 404"}[status]) || strings.Contains(log, "sk-") {
			t.Fatalf("%d: %s", status, log)
		}
	}
}

// A model that passes the check and fails later is named by its place in the list.
func TestUnusableModelIsNamedByItsPosition(t *testing.T) {
	for position, broken := range map[string]string{"second opinion": DefaultSecondModel, "fallback": "claude-haiku-5-5"} {
		srv, _ := modelsServer(func(model string, check bool) (int, string) {
			switch {
			case check:
				return 200, message("end_turn", textBlock("ok"))
			case model == broken:
				return 403, anthropicError("permission_error")
			case position == "fallback":
				return 200, message("end_turn", textBlock(noCityAnswer))
			}
			return 200, message("end_turn", textBlock(terraAnswer(terraRegex)))
		})
		store := flintStore()
		run := anthropicRun(t, store, srv.URL)
		if position == "fallback" {
			run.fallback = broken
		}
		var lines []string
		run.progress = func(s string) { lines = append(lines, s) }
		out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
		srv.Close()
		last := store.answers[0]
		for _, a := range store.answers {
			if a.Model == broken {
				last = a
			}
		}
		if err != nil || out.Stopped != stopModel || out.Errors != 0 || last.Status != statusIncomplete || last.Verdict != verdictStopped ||
			!strings.Contains(strings.Join(lines, "\n"), "the "+position+" model cannot be used (HTTP 403") {
			t.Fatalf("%s: %+v %v %+v %v", position, out, err, last, lines)
		}
	}
}

func TestModelCheckStopsBeforeTheFirstPaidQuestion(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		stopped string
		err     error
		tries   int
	}{
		"400":        {400, anthropicError("invalid_request_error"), stopModel, nil, 1},
		"403":        {403, anthropicError("permission_error"), stopModel, nil, 1},
		"404":        {404, anthropicError("not_found_error"), stopModel, nil, 1},
		"500":        {500, anthropicError("api_error"), stopModel, nil, maxAttempts},
		"unreadable": {200, "<html>", stopModel, nil, 1},
		"credit":     {402, anthropicError("billing_error"), stopCredit, nil, 1},
		"key":        {401, anthropicError("authentication_error"), "", ErrInvalidAnthropicKey, 1},
	} {
		// The first model passes, the second fails.
		srv, bodies := modelsServer(func(model string, check bool) (int, string) {
			if model == DefaultSecondModel {
				return tc.status, tc.body
			}
			return 200, message("end_turn", textBlock("ok"))
		})
		store := newFakeStore()
		run := anthropicRun(t, store, srv.URL)
		run.fallback = "claude-haiku-5-5"
		var lines []string
		run.progress = func(s string) { lines = append(lines, s) }
		out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
		srv.Close()
		if err != tc.err || out.Stopped != tc.stopped || out.Requests != 0 || len(store.answers) != 0 || len(*bodies) != 1+tc.tries {
			t.Errorf("%s: %+v %v after %d", name, out, err, len(*bodies))
		}
		for _, b := range *bodies {
			if !isCheck([]byte(b)) || strings.Contains(b, "carrier") {
				t.Errorf("%s: sent %s", name, b)
			}
		}
		log := strings.Join(lines, "\n")
		if strings.Contains(log, "sk-") || (tc.stopped == stopModel && !strings.Contains(log, "the second opinion model cannot be used")) {
			t.Errorf("%s: %s", name, log)
		}
	}
}

func TestModelCheckPassesOnAnyReadableAnswer(t *testing.T) {
	for name, body := range map[string]string{
		"empty":   message("max_tokens"),
		"refusal": message("refusal"),
	} {
		srv, bodies := modelsServer(func(_ string, check bool) (int, string) {
			if check {
				return 200, body
			}
			return 200, message("end_turn", textBlock(noCityAnswer))
		})
		run := anthropicRun(t, newFakeStore(), srv.URL)
		run.fallback = DefaultSecondModel // two distinct models: two checks
		out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
		srv.Close()
		// Two checks and two questions, one of each at $0.007 and $0.014; the checks are no requests of the cap.
		if err != nil || out.Stopped != "" || out.Requests != 2 || len(*bodies) != 4 || out.CostUSD < 0.0419 || out.CostUSD > 0.0421 {
			t.Errorf("%s: %+v %v after %d", name, out, err, len(*bodies))
		}
	}
}

func TestModelCheckOfOpenRouter(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		stopped string
	}{
		"empty answer": {200, completion("", 0), ""},
		"no choices":   {200, `{}`, stopModel},
		"moderation":   {403, `{"error":{"metadata":{"reasons":["x"]}}}`, stopModel},
		"error in 200": {200, `{"error":{"message":"m"}}`, stopModel},
	} {
		asked := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			switch {
			case strings.HasSuffix(r.URL.Path, "/key"):
				io.WriteString(w, `{"data":{"limit_remaining":null}}`)
			case isCheck(raw):
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			default:
				asked++
				io.WriteString(w, completion(noCityAnswer, 0))
			}
		}))
		run := &proposeRun{store: newFakeStore(), api: fakeClient(srv.URL), model: "m/a", second: "m/b", parallel: 1,
			loadGeo: func(context.Context) (*geoIndex, error) { return testGeoIndex(t), nil }}
		out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
		srv.Close()
		if err != nil || out.Stopped != tc.stopped || (asked == 0) != (tc.stopped != "") {
			t.Errorf("%s: %+v %v asked %d", name, out, err, asked)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	p := Pipeline{AnthropicKey: testAnthropicKey, OpenRouterKey: "sk-or", AnthropicURL: srv.URL, OpenRouterURL: srv.URL}
	api := p.llmAPI(DefaultModel)
	for _, model := range []string{DefaultModel, "m/a"} {
		_, aerr := api.chat(context.Background(), model, "p")
		if aerr == nil || aerr.Kind != apiOther || aerr.Status != http.StatusTemporaryRedirect {
			t.Errorf("%s: %+v", model, aerr)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the redirect target got %d requests", n)
	}
}

func TestEachAPIGetsItsOwnKey(t *testing.T) {
	an := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock("x")) })
	defer an.Close()
	var orHeader http.Header
	or := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orHeader = r.Header.Clone()
		io.WriteString(w, completion("x", 0))
	}))
	defer or.Close()
	p := Pipeline{AnthropicKey: testAnthropicKey, OpenRouterKey: "sk-or-key", AnthropicURL: an.URL, OpenRouterURL: or.URL}
	api := p.llmAPI(DefaultModel)
	for _, model := range []string{DefaultModel, "m/a"} {
		if _, aerr := api.chat(context.Background(), model, "p"); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if an.header.Get("x-api-key") != testAnthropicKey || an.header.Get("Authorization") != "" {
		t.Fatalf("anthropic got %v", an.header)
	}
	if orHeader.Get("Authorization") != "Bearer sk-or-key" || orHeader.Get("x-api-key") != "" {
		t.Fatalf("openrouter got %v", orHeader)
	}
}

func TestBlockedSecondOpinionLeavesTheMainAnswerComplete(t *testing.T) {
	an, _ := modelsServer(func(model string, check bool) (int, string) {
		if !check && model == DefaultSecondModel {
			return 200, message("refusal")
		}
		return 200, message("end_turn", textBlock(terraAnswer(terraRegex)))
	})
	defer an.Close()
	or := (&fakeAPI{chat: func(string, string, int) (int, string) {
		return 403, `{"error":{"metadata":{"reasons":["x"],"flagged_input":"y"}}}`
	}}).server()
	defer or.Close()
	for _, second := range []string{DefaultSecondModel, "m/luna"} {
		store := flintStore()
		run := anthropicRun(t, store, an.URL)
		run.api = llmRouter{first: DefaultModel, anthropic: fakeAnthropic(an.URL), openRouter: fakeClient(or.URL)}
		run.second = second
		out, err := run.execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{})
		main, sec := store.answer("carrier.net", kindPropose), store.answer("carrier.net", kindSecond)
		if err != nil || out.Disputed != 1 || out.Incomplete != 0 || out.Overrides != 0 || out.Stopped != "" ||
			main.Status != statusComplete || main.Verdict != verdictAccepted || main.Disputed != 1 || sec.Status != statusComplete || sec.Verdict != verdictBlocked {
			t.Fatalf("%s: %+v %v main %+v second %+v", second, out, err, main, sec)
		}
	}
}

func TestAFailedRequestStoresWhatItCost(t *testing.T) {
	store := newFakeStore()
	srv := newAnthropicServer(func(int) (int, string) { return 200, message("refusal") })
	defer srv.Close()
	if _, err := anthropicRun(t, store, srv.URL).execute(context.Background(), map[string]*domainInfo{"carrier.net": carrierDomain()}, ProposeOptions{}); err != nil {
		t.Fatal(err)
	}
	if a := store.answers[0]; a.TokensIn != 1000 || a.TokensOut != 500 || a.Cost != 0.007 {
		t.Fatalf("%+v", a)
	}
	// An empty answer to a pack: split over its domains.
	store = newFakeStore()
	api := &fakeAPI{chat: func(string, string, int) (int, string) { return 200, completion("", 0.01) }}
	run, closeSrv := newTestRun(t, store, api)
	defer closeSrv()
	if _, err := run.execute(context.Background(), smallPack(), ProposeOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, a := range store.answers {
		if a.TokensIn != 50 || a.TokensOut != 25 || a.Cost != 0.005 {
			t.Fatalf("%+v", a)
		}
	}
	if len(store.answers) != 2 {
		t.Fatalf("%d answers", len(store.answers))
	}
}

func TestOnlyTheFirstModelsVendorCountsAgainstItsCredit(t *testing.T) {
	remaining := 0.02
	run := &proposeRun{model: "openai/a", maxReq: 10, remaining: &remaining}
	run.addCost(DefaultSecondModel, 1)
	if !run.take() {
		t.Fatalf("Anthropic cost counted against OpenRouter's credit: %s", run.stopped)
	}
	run.addCost("openai/b", 1)
	if run.take() || run.stopped != stopCredit {
		t.Fatalf("OpenRouter cost not counted: %q", run.stopped)
	}
}

func TestOpenRouterFailureInsideA200(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		kind  apiKind
		calls int
	}{
		"temporary, number": {`{"error":{"message":"m","code":429}}`, apiTemporary, maxAttempts},
		"temporary, string": {`{"error":{"message":"m","code":"502"}}`, apiTemporary, maxAttempts},
		"credit, number":    {`{"error":{"message":"m","code":402}}`, apiStopCredit, 1},
		"credit, string":    {`{"error":{"message":"m","code":"402"}}`, apiStopCredit, 1},
		"credit, no code":   {`{"error":{"message":"m","metadata":{"limit_source":"openrouter_key_limit"}}}`, apiStopCredit, 1},
		"no code":           {`{"error":{"message":"m"}}`, apiOther, 1},
	} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			io.WriteString(w, tc.body)
		}))
		c := fakeClient(srv.URL)
		c.backoff = time.Millisecond
		_, aerr := c.chat(context.Background(), "m/a", "p")
		srv.Close()
		if aerr == nil || aerr.Kind != tc.kind || calls != tc.calls || aerr.Reason == "unreadable response" {
			t.Errorf("%s: %+v after %d", name, aerr, calls)
		}
	}
}

// The twins of the single-domain privacy check for the two other prompts.
func TestAnthropicPackAndSecondOpinionCarryPatternsOnly(t *testing.T) {
	check := func(body string, infos map[string]*domainInfo) {
		t.Helper()
		for _, d := range infos {
			for _, n := range d.Names {
				if strings.Contains(body, n.IP) || strings.Contains(body, n.PTR) {
					t.Fatalf("leaks %s %s:\n%s", n.IP, n.PTR, body)
				}
			}
		}
	}
	srv := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock(`{"domains": {}}`)) })
	defer srv.Close()
	pack := smallPack()
	if _, err := anthropicRun(t, newFakeStore(), srv.URL).execute(context.Background(), pack, ProposeOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(srv.bodies) != 1 || !strings.Contains(srv.bodies[0], "a.de") || !strings.Contains(srv.bodies[0], "b.de") {
		t.Fatalf("pack %v", srv.bodies)
	}
	check(srv.bodies[0], pack)

	// carrier.net's names with numbers that no pattern keeps.
	info := domainWith("carrier.net", "", "r71.fnt", "r72.fnt", "r73.ams", "r74.ams", "r75.muc", "r76.muc")
	second := newAnthropicServer(func(int) (int, string) { return 200, message("end_turn", textBlock(terraAnswer(terraRegex))) })
	defer second.Close()
	out, err := anthropicRun(t, flintStore(), second.URL).execute(context.Background(), map[string]*domainInfo{"carrier.net": info}, ProposeOptions{})
	if err != nil || out.Disagreements != 1 || len(second.bodies) != 2 || !strings.Contains(second.bodies[1], DefaultSecondModel) ||
		!strings.Contains(second.bodies[1], "r0.fnt.carrier.net") {
		t.Fatalf("%+v %v %v", out, err, second.bodies)
	}
	check(second.bodies[1], map[string]*domainInfo{"carrier.net": info})
}
