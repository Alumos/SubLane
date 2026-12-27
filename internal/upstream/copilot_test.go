package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestCopilotDeviceCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	pending, called := true, false
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		auth := r.Header.Get("Authorization")
		switch r.URL.Host + r.URL.Path {
		case "github.com/login/device/code":
			body = `{"device_code":"private","user_code":"FAKE-CODE","verification_uri":"https://github.com/login/device","interval":1,"expires_in":600}`
		case "github.com/login/oauth/access_token":
			if r.FormValue("device_code") != "private" {
				t.Fatal("missing device code")
			}
			body = `{"access_token":"synthetic-github"}`
			if pending {
				body = `{"error":"slow_down"}`
			}
		case "api.github.com/user":
			if auth != "Bearer synthetic-github" {
				t.Fatal("missing GitHub authorization")
			}
			body = `{"id":12345}`
		case "api.github.com/copilot_internal/v2/token":
			if auth != "Bearer synthetic-github" {
				t.Fatal("incorrect exchange credential")
			}
			body = fmt.Sprintf(`{"token":"synthetic-short","expires_at":%d,"endpoints":{"api":"https://api.business.githubcopilot.com"}}`, time.Now().Add(time.Hour).Unix())
		case "api.business.githubcopilot.com/models":
			body = `{"data":[{"id":"gpt-5.3-codex","supported_endpoints":["/chat/completions"]},{"id":"gpt-6-sol","policy":{"state":"disabled"}}]}`
		case "api.business.githubcopilot.com/meta":
			body = `{"auto":{"tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","enabled":false}]}}`
		case "api.business.githubcopilot.com/chat/completions":
			called = true
			body = "data: " + `{"id":"synthetic","object":"chat.completion","model":"gpt-5.3-codex","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
		if strings.HasSuffix(r.URL.Host, "githubcopilot.com") && auth != "Bearer synthetic-short" {
			t.Fatal("incorrect execution token")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	defer client.Close()
	a, err := client.BeginDevice(ctx, "copilot")
	if err != nil || a.Interval != 5 || a.UserCode != "FAKE-CODE" {
		t.Fatal("begin device", err)
	}
	_, err = client.ExchangeDevice(ctx, "copilot", a.DeviceCode)
	var wait *DevicePendingError
	if !errors.As(err, &wait) || !wait.SlowDown {
		t.Fatal("expected slow down", err)
	}
	pending = false
	cred, err := client.ExchangeDevice(ctx, "copilot", a.DeviceCode)
	if err != nil || cred.AccountID != "12345" || cred.RefreshToken != "synthetic-github" {
		t.Fatal("exchange", err)
	}
	cred, err = client.Refresh(ctx, cred)
	if err != nil || sdkAuth(cred).Metadata["refresh_token"] != nil {
		t.Fatal("refresh", err)
	}
	models, err := client.Models(ctx, cred)
	if err != nil || len(models) != 2 || models[0].ID != "gpt-5.3-codex" || models[1].ID != "fusion-standard" {
		t.Fatal("catalog", models, err)
	}
	res, err := client.Chat(ctx, cred, []byte(`{"model":"gpt-5.3-codex","messages":[{"role":"user","content":"synthetic"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if !called || res.StatusCode != 200 {
		t.Fatal("execution", res.StatusCode)
	}
}

func TestCopilotRejectsUntrustedAPI(t *testing.T) {
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.github.com" {
			t.Fatal("untrusted endpoint reached")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"token":"synthetic-access","expires_at":9999999999,"endpoints":{"api":"https://other.example.test"}}`))}, nil
	}))
	defer client.Close()
	if _, err := client.Refresh(context.Background(), accounts.Credential{Provider: "copilot", RefreshToken: "synthetic-github"}); err == nil {
		t.Fatal("accepted untrusted endpoint")
	}
}
