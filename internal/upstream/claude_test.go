package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

func syntheticClaudeCredential() accounts.Credential {
	return accounts.Credential{Provider: "claude", AccountID: "00000000-0000-4000-8000-000000000001", AccessToken: "sk-ant-oat01-synthetic-test", ExpiresAt: time.Now().Add(time.Hour).Unix(), Metadata: map[string]json.RawMessage{"account_uuid": json.RawMessage(`"00000000-0000-4000-8000-000000000001"`)}}
}

func TestClaudeVersionSnapshotChangesWithoutMutatingInFlightRequest(t *testing.T) {
	var version atomic.Value
	version.Store("2.200.0")
	var resolutions atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	client := NewWithOptions(Options{ClaudeVersion: func() string { resolutions.Add(1); return version.Load().(string) }, Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		wireVersion := claudeWireVersion(raw)
		if wireVersion == "2.200.0" {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if r.Header.Get("User-Agent") != "claude-cli/"+wireVersion+" (external, cli)" {
			t.Error("request identity changed across a version update")
		}
		return syntheticClaudeStream(), nil
	})})
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	request := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"Synthetic prompt."}],"reasoning_effort":"medium"}`)
	done := make(chan error, 1)
	go func() {
		response, err := client.Chat(ctx, syntheticClaudeCredential(), request, nil)
		if err == nil {
			response.Body.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first request did not reach its upstream")
	}
	version.Store("2.201.0")
	response, err := client.Chat(ctx, syntheticClaudeCredential(), request, nil)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	response.Body.Close()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if resolutions.Load() != 2 || len(client.runtime.manager.List()) != 0 {
		t.Fatal("version snapshots or credential isolation violated", resolutions.Load())
	}
}

func claudeWireVersion(body []byte) string {
	match := regexp.MustCompile(`cc_version=([0-9]+\.[0-9]+\.[0-9]+)`).FindSubmatch(body)
	if len(match) == 2 {
		return string(match[1])
	}
	return ""
}

func syntheticClaudeStream() *http.Response {
	body := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_synthetic\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Synthetic response.\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestClaudeMessagesPreserveCachePrefixAcrossBetaHeaderLines(t *testing.T) {
	const session = "00000000-0000-4000-8000-000000000099"
	var firstSystem, firstMessage json.RawMessage
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		var sent struct {
			System   []json.RawMessage `json:"system"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			return nil, err
		}
		if len(sent.System) != 3 || len(sent.Messages) == 0 {
			t.Error("native system or message prefix changed shape")
		} else if firstSystem == nil {
			firstSystem, firstMessage = sent.System[2], sent.Messages[0]
		} else if string(firstSystem) != string(sent.System[2]) || string(firstMessage) != string(sent.Messages[0]) {
			t.Error("identical cacheable prefix changed when beta headers were split")
		}
		return syntheticClaudeStream(), nil
	}))
	defer client.Close()
	credential := accounts.WithClaudeDeviceID(syntheticClaudeCredential(), strings.Repeat("b", 64))
	userID := `{"device_id":"` + strings.Repeat("a", 64) + `","account_uuid":"","session_id":"` + session + `"}`
	encoded, err := json.Marshal(userID)
	if err != nil {
		t.Fatal(err)
	}
	const scope = "prompt-caching-scope-2026-01-05"
	const code = "claude-code-20250219"
	for i, betas := range [][]string{{scope + "," + code}, {scope, code}} {
		headers := http.Header{"User-Agent": {"claude-cli/" + DefaultClaudeVersion + " (external, cli)"}, "X-App": {"cli"}, "X-Claude-Code-Session-Id": {session}, "Anthropic-Beta": betas}
		messages := `{"role":"user","content":[{"type":"text","text":"Synthetic opening","cache_control":{"type":"ephemeral"}}]}`
		if i > 0 {
			messages += `,{"role":"assistant","content":"Synthetic response"},{"role":"user","content":"Next"}`
		}
		body := `{"model":"claude-opus-5-6","max_tokens":1024,"stream":true,"metadata":{"user_id":` + string(encoded) + `},"system":[
			{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.293.abc; cc_entrypoint=cli; cch=abcde;"},
			{"type":"text","text":"You are Claude Code, Anthropic's official CLI tool for Claude."},
			{"type":"text","text":"Synthetic instructions","cache_control":{"type":"ephemeral"}}
		],"messages":[` + messages + `]}`
		response, err := client.Messages(t.Context(), credential, []byte(body), headers)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestClaudeTranscriptReview(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"text blocks", `{"system":"Give <severity>","messages":[{"role":"user","content":[{"type":"text","text":" <transcript>action"}]}]}`, true},
		{"tools available", `{"system":"Give <severity>","tools":[{"name":"read_file"}],"messages":[{"role":"user","content":"<transcript>action"}]}`, false},
		{"ordinary user", `{"system":"Use <block>","messages":[{"role":"user","content":"Explain <transcript>"}]}`, false},
		{"assistant transcript", `{"system":"Use <block>","messages":[{"role":"assistant","content":"<transcript>action"}]}`, false},
		{"unrelated system", `{"system":"Summarize","messages":[{"role":"user","content":"<transcript>action"}]}`, false},
	} {
		if got := claudeTranscriptReview([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: detected review = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClaudeCodeChecksKeepCachedSystemBeforeChangingInput(t *testing.T) {
	const session = "00000000-0000-4000-8000-000000000099"
	actions := []string{"First action", "Second action"}
	rules := strings.Repeat("Synthetic review rule. ", 6700) + "Return <block>yes</block> or <block>no</block>."
	var calls int
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		var sent struct {
			Model  string `json:"model"`
			System []struct {
				Text  string                     `json:"text"`
				Cache struct{ Type, TTL string } `json:"cache_control"`
			} `json:"system"`
			Messages []struct{ Role, Content string } `json:"messages"`
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			return nil, err
		}
		calls++
		if sent.Model != "claude-opus-5-6" || len(sent.Messages) != 1 || len(sent.System) < 1 {
			t.Errorf("check %d: expected one user message after the system prefix, got %d messages", calls, len(sent.Messages))
		} else if calls > len(actions) || sent.Messages[0].Role != "user" || sent.Messages[0].Content != "<transcript>"+actions[calls-1]+"</transcript>" {
			t.Errorf("check %d: changed the action under review", calls)
		} else if last := sent.System[len(sent.System)-1]; last.Text != rules || last.Cache.Type != "ephemeral" || last.Cache.TTL != "1h" {
			t.Errorf("check %d: lost the cacheable system instructions or their TTL", calls)
		}
		if strings.Contains(sent.Metadata.UserID, `"fallback_check":1`) != (calls == 1) {
			t.Error("classifier fallback metadata changed")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"message","id":"msg_check","role":"assistant","content":[{"type":"text","text":"Synthetic verdict"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":11}}`))}, nil
	}))
	defer client.Close()
	credential := accounts.WithClaudeDeviceID(syntheticClaudeCredential(), strings.Repeat("b", 64))
	headers := http.Header{"User-Agent": {"claude-cli/" + DefaultClaudeVersion + " (external, cli)"}, "X-App": {"cli"}, "X-Claude-Code-Session-Id": {session}, "Anthropic-Beta": {"prompt-caching-scope-2026-01-05"}}
	for i, action := range actions {
		userID := map[string]any{"device_id": strings.Repeat("a", 64), "account_uuid": "", "session_id": session}
		if i == 0 {
			userID["fallback_check"] = 1
		}
		encoded, err := json.Marshal(userID)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{
			"model": "claude-opus-5-6", "max_tokens": 1024,
			"metadata": map[string]string{"user_id": string(encoded)},
			"system": []map[string]any{
				{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.293.abc; cc_entrypoint=cli; cch=abcde;"},
				{"type": "text", "text": rules, "cache_control": map[string]string{"type": "ephemeral", "ttl": "1h"}},
			},
			"messages": []map[string]string{{"role": "user", "content": "<transcript>" + action + "</transcript>"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Messages(t.Context(), credential, body, headers)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatal(response.StatusCode)
		}
	}
	if calls != len(actions) {
		t.Fatal("each action must receive its own review")
	}
}

func TestClaudeFallbackCheckPreservesDisabledIdentityRewrite(t *testing.T) {
	body := []byte(`{"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}}`)
	opts := ClaudeUserIDOptions{Mode: "off", DeviceID: "different", SessionID: "different", fallbackCheck: true}
	updated, changed := RewriteClaudeUserID(body, opts)
	if !changed || string(updated) != `{"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\",\"fallback_check\":1}"}}` {
		t.Fatal("expected only the original review marker to be restored")
	}
	if _, changed := RewriteClaudeUserID(updated, opts); changed {
		t.Fatal("repeated rewrite should preserve the existing marker")
	}
	if _, changed := RewriteClaudeUserID([]byte(`{"messages":[]}`), opts); changed {
		t.Fatal("disabled identity rewrite created metadata")
	}
}

func TestClaudeOpus55UsesSupportedVersionAndAdaptiveThinking(t *testing.T) {
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Thinking struct {
				Type   string `json:"type"`
				Budget *int64 `json:"budget_tokens"`
			} `json:"thinking"`
			Output struct {
				Effort string `json:"effort"`
			} `json:"output_config"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		version := claudeWireVersion(raw)
		if version == "2.1.258" || version == "" || r.Header.Get("User-Agent") != "claude-cli/"+version+" (external, cli)" || body.Thinking.Type != "adaptive" || body.Thinking.Budget != nil || body.Output.Effort != "medium" {
			return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"synthetic incompatible Claude client or thinking"}}`))}, nil
		}
		return syntheticClaudeStream(), nil
	}))
	defer client.Close()
	response, err := client.Chat(context.Background(), syntheticClaudeCredential(), []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"Synthetic prompt."}],"reasoning_effort":"medium"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("Claude rejected its version/thinking contract: HTTP %d", response.StatusCode)
	}
}

func TestAdaptiveClaudeTranslationPreservesEffortAndOutputLimit(t *testing.T) {
	for _, test := range []struct {
		name, model, effort, thinking string
		limit                         int64
	}{
		{"Opus medium", "claude-opus-5-5", "medium", "adaptive", 64},
		{"Opus minimum", "claude-opus-5-5", "none", "adaptive", 96},
		{"Opus suffix", "claude-opus-5-5(high)", "medium", "adaptive", 80},
		{"Sonnet medium", "claude-sonnet-5-5", "medium", "adaptive", 64},
		{"Sonnet minimum", "claude-sonnet-5-5", "none", "between_tools", 96},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var native struct {
					Max      int64 `json:"max_tokens"`
					Thinking struct {
						Type   string `json:"type"`
						Budget *int64 `json:"budget_tokens"`
					} `json:"thinking"`
					Output struct {
						Effort string `json:"effort"`
					} `json:"output_config"`
				}
				if err := json.Unmarshal(raw, &native); err != nil {
					t.Fatal(err)
				}
				effort := test.effort
				if effort == "none" {
					effort = "low"
				}
				if strings.Contains(test.model, "(high)") {
					effort = "high"
				}
				if native.Max != test.limit || native.Thinking.Type != test.thinking || native.Thinking.Budget != nil || native.Output.Effort != effort {
					t.Errorf("lost client intent: output limit=%d thinking=%s effort=%s", native.Max, native.Thinking.Type, native.Output.Effort)
				}
				return syntheticClaudeStream(), nil
			}))
			defer client.Close()
			body, _ := json.Marshal(map[string]any{"model": test.model, "messages": []map[string]string{{"role": "user", "content": "Synthetic prompt."}}, "max_tokens": test.limit, "reasoning_effort": test.effort})
			response, err := client.Chat(context.Background(), syntheticClaudeCredential(), body, nil)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
		})
	}
}

func TestClaudeNativeAdaptiveAndResponsesRequests(t *testing.T) {
	for _, native := range []bool{false, true} {
		client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Max      int `json:"max_tokens"`
				Thinking struct {
					Type, Display string
					Budget        *int `json:"budget_tokens"`
				} `json:"thinking"`
				Output struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			if body.Max != 128 || body.Thinking.Type != "adaptive" || body.Thinking.Budget != nil || body.Output.Effort != "high" {
				t.Fatal("native/Responses contract lost", body)
			}
			if !native {
				return syntheticClaudeStream(), nil
			}
			if body.Thinking.Display != "omitted" {
				t.Fatal("native display intent changed")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"msg_synthetic","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Synthetic response."}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
		}))
		var response *Stream
		var err error
		if native {
			response, err = client.Messages(context.Background(), syntheticClaudeCredential(), []byte(`{"model":"claude-opus-5-5","max_tokens":128,"messages":[{"role":"user","content":"Synthetic prompt."}],"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"}}`), nil)
		} else {
			response, err = client.Responses(context.Background(), syntheticClaudeCredential(), []byte(`{"model":"claude-opus-5-5","max_output_tokens":128,"input":"Synthetic prompt.","reasoning":{"effort":"high"}}`), nil, false)
		}
		if err != nil {
			client.Close()
			t.Fatal(err)
		}
		response.Body.Close()
		client.Close()
	}
}

func TestClaudePreservedThinkingReplay(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5"} {
		for _, stream := range []bool{false, true} {
			for _, policy := range []string{"", "error"} {
				name := model + "/http"
				if stream {
					name = model + "/stream"
				}
				wantPolicy := policy
				if wantPolicy == "" {
					wantPolicy = "drop_block"
				}
				t.Run(name+"/"+wantPolicy, func(t *testing.T) {
					calls := 0
					client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
						calls++
						raw, err := io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						var body struct {
							Thinking struct {
								Type         string `json:"type"`
								BlockBinding struct {
									Policy string `json:"prefix_mismatch_behavior"`
								} `json:"block_binding"`
							} `json:"thinking"`
						}
						if err := json.Unmarshal(raw, &body); err != nil {
							return nil, err
						}
						if body.Thinking.Type != "adaptive" || body.Thinking.BlockBinding.Policy != wantPolicy {
							t.Errorf("replayed thinking lost its binding policy: type=%s policy=%s, want adaptive/%s", body.Thinking.Type, body.Thinking.BlockBinding.Policy, wantPolicy)
						}
						if !strings.Contains(string(raw), "synthetic-redacted-thinking") {
							t.Error("replayed thinking was lost")
						}
						var betas string
						// The SDK preserves lowercase wire headers in its CLI profile.
						for key, values := range r.Header {
							if strings.EqualFold(key, "Anthropic-Beta") {
								betas = strings.Join(values, ",")
							}
						}
						if !strings.Contains(betas, "thinking-binding-controls-2026-08-01") {
							t.Errorf("replayed thinking lost its required beta header: %s", betas)
						}
						if stream {
							return syntheticClaudeStream(), nil
						}
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"msg_synthetic","type":"message","role":"assistant","model":"` + model + `","content":[{"type":"text","text":"Synthetic response."}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
					}))
					defer client.Close()
					thinking := map[string]any{"type": "adaptive"}
					if policy != "" {
						thinking["block_binding"] = map[string]string{"prefix_mismatch_behavior": policy}
					}
					raw, err := json.Marshal(map[string]any{
						"model": model, "max_tokens": 128, "stream": stream, "thinking": thinking,
						"messages": []map[string]any{
							{"role": "user", "content": "Synthetic prompt."},
							{"role": "assistant", "content": []map[string]string{{"type": "redacted_thinking", "data": "synthetic-redacted-thinking"}, {"type": "text", "text": "Synthetic earlier response."}}},
							{"role": "user", "content": "Synthetic continuation."},
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					response, err := client.Messages(context.Background(), syntheticClaudeCredential(), raw, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer response.Body.Close()
					if _, err := io.ReadAll(response.Body); err != nil || response.StatusCode != 200 || calls != 1 {
						t.Fatal("replayed thinking request failed", err, response.StatusCode, calls)
					}
				})
			}
		}
	}
}

func TestAdaptiveClaudeRejectsUnsupportedNativeControlsBeforeIO(t *testing.T) {
	calls := 0
	client := NewWithTransport(usageTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return syntheticClaudeStream(), nil
	}))
	defer client.Close()
	for _, extra := range []string{
		`"thinking":{"type":"enabled","budget_tokens":4096}`,
		`"thinking":{"type":"disabled"}`,
		`"thinking":{"type":"invalid"}`,
		`"tool_choice":{"type":"any"}`,
		`"thinking":{"type":"adaptive"},"output_config":{"effort":"invalid"}`,
	} {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":128,"messages":[{"role":"user","content":"Synthetic prompt."}],` + extra + `}`)
		if _, err := client.Messages(context.Background(), syntheticClaudeCredential(), body, nil); !errors.Is(err, ErrInput) {
			t.Fatal("unsupported native control reached execution", err)
		}
	}
	if calls != 0 {
		t.Fatal("rejected requests consumed upstream IO", calls)
	}
}

func TestClaudeDiscoveryUsesConfiguredClientIdentity(t *testing.T) {
	calls := 0
	client := NewWithOptions(Options{ClaudeVersion: func() string { return "2.200.0" }, Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("User-Agent") != "claude-cli/2.200.0 (external, cli)" {
			t.Error("discovery lost the configured client version")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"synthetic-model"}]}`))}, nil
	})})
	defer client.Close()
	models, err := client.Models(context.Background(), syntheticClaudeCredential())
	if err != nil || len(models) != 1 || calls != 1 {
		t.Fatal(models, err, calls)
	}
}
