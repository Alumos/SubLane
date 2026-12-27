package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestUltraQuota(t *testing.T) {
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://generativelanguage.googleapis.com/v1alpha:getUsagePerUserQuota" || r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Fatal("incorrect quota request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"remainingPercentage":23.5,"resetTime":"2034-05-01T00:00:00Z"}`))}, nil
	}))
	defer client.Close()
	usage, err := client.Usage(context.Background(), accounts.Credential{Provider: "google-ultra", AccessToken: "synthetic-token"})
	if err != nil || len(usage.Limits) != 1 {
		t.Fatal("quota", err)
	}
	w := usage.Limits[0].Windows[0]
	if w.Kind != "monthly" || w.ResetAt == nil || w.UsedPercent == nil || *w.UsedPercent != 76.5 {
		t.Fatal("incorrect monthly quota")
	}
}

func TestUltraCatalogAndInference(t *testing.T) {
	called := false
	client := NewWithOptions(Options{GoogleUltra: UltraOptions{ClientID: "fake-client", ClientSecret: "fake-secret", ClientVersion: "test/1"}, Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "generativelanguage.googleapis.com" || r.URL.Path != "/v1beta/interactions:createPerUserQuota" || r.Header.Get("Authorization") != "Bearer fake-access" || r.Header.Get("x-goog-api-client") != "test/1" {
			t.Fatal("invalid inference target", r.URL.Path)
		}
		called = true
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"event_type\":\"interaction.complete\",\"interaction\":{\"id\":\"fake\",\"status\":\"completed\"}}\n\n"))}, nil
	})})
	defer client.Close()
	cred := accounts.Credential{Provider: "google-ultra", AccountID: "synthetic-id", AccessToken: "fake-access", RefreshToken: "fake-refresh", Metadata: map[string]json.RawMessage{"dpop": json.RawMessage(`{"private":"synthetic"}`)}}
	auth := sdkAuth(cred)
	if auth.Metadata["dpop"] != nil || auth.Metadata["refresh_token"] != nil {
		t.Fatal("private material reached execution")
	}
	models, err := client.Models(t.Context(), cred)
	if err != nil || len(models) == 0 {
		t.Fatal("no Ultra models", err)
	}
	res, err := client.Chat(t.Context(), cred, []byte(`{"model":"`+models[0].ID+`","messages":[{"role":"user","content":"synthetic"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if !called || res.StatusCode != 200 {
		t.Fatal("missing inference", res.StatusCode)
	}
}

func TestUltraQuotaOmittedZeroAndEmptyResponse(t *testing.T) {
	for _, tc := range []struct {
		body    string
		invalid bool
	}{
		{`{"resetTime":"2034-05-01T00:00:00Z"}`, false},
		{`{"remaining_percentage":0,"reset_time":"2034-05-01T00:00:00Z"}`, false},
		{`{}`, true}, {`{"remainingPercentage":101}`, true},
	} {
		client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}))
		usage, err := client.Usage(t.Context(), accounts.Credential{Provider: "google-ultra", AccessToken: "synthetic-token"})
		client.Close()
		if tc.invalid {
			if err == nil {
				t.Error("invalid usage accepted")
			}
			continue
		}
		if err != nil || len(usage.Limits) != 1 {
			t.Error("missing usage", err)
			continue
		}
		w := usage.Limits[0].Windows[0]
		if w.ResetAt == nil || w.UsedPercent == nil || *w.UsedPercent != 100 {
			t.Error("missed exhausted quota")
		}
	}
}
