package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/upstream"
)

type ultraTransport func(*http.Request) (*http.Response, error)

func (fn ultraTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestUltraLoginAndRefresh(t *testing.T) {
	f, _ := deviceFlow(t)
	ctx := context.Background()
	var nonce string
	calls := 0
	client := upstream.NewWithOptions(upstream.Options{GoogleUltra: upstream.UltraOptions{ClientID: "fake-client", ClientSecret: "fake-secret", ClientVersion: "test/1"}, Transport: ultraTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://oauth2.googleapis.com/token" || r.Header.Get("DPoP") == "" || r.FormValue("client_id") != "fake-client" || r.FormValue("client_secret") != "fake-secret" {
			t.Fatal("incorrect token request")
		}
		body := ""
		headers := http.Header{"Content-Type": {"application/json"}}
		status := 200
		switch calls {
		case 1:
			if r.FormValue("code_verifier") == "" || r.FormValue("code") != "synthetic-code" || r.FormValue("redirect_uri") != "http://127.0.0.1:8787/oauth2callback" {
				t.Fatal("missing authorization binding")
			}
			claims, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "sub": "synthetic-id", "aud": "fake-client", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
			token := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
			body = fmt.Sprintf(`{"id_token":%q,"access_token":"fake-access","refresh_token":"fake-refresh","token_type":"Bearer","expires_in":60,"scope":"openid email profile https://www.googleapis.com/auth/generative-language.peruserquota"}`, token)
		case 2, 3:
			if r.FormValue("refresh_token") != "fake-refresh" {
				t.Fatal("lost grant")
			}
			if calls == 2 {
				status = 400
				headers.Set("DPoP-Nonce", "synthetic-nonce")
				body = `{"error":"use_dpop_nonce"}`
			} else {
				parts := strings.Split(r.Header.Get("DPoP"), ".")
				if len(parts) != 3 {
					t.Fatal("malformed DPoP proof")
				}
				header, _ := base64.RawURLEncoding.DecodeString(parts[0])
				if strings.Contains(string(header), `"d":`) {
					t.Fatal("private device key disclosed")
				}
				proof, _ := base64.RawURLEncoding.DecodeString(parts[1])
				if !strings.Contains(string(proof), "synthetic-nonce") {
					t.Fatal("missing nonce")
				}
				body = `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`
			}
		default:
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: headers}, nil
	})})
	defer client.Close()
	f.accounts.EnableUltra()
	f.provider = client
	a, err := f.BeginProvider(ctx, "google-ultra", "synthetic", "Synthetic Ultra", "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(a.URL)
	if err != nil || u.Host != "accounts.google.com" || u.Query().Get("state") != a.State || u.Query().Get("code_challenge") == "" || strings.Contains(a.URL, "fake-secret") {
		t.Fatal("invalid login URL")
	}
	nonce = u.Query().Get("nonce")
	callback := a.CallbackURL + "?state=" + a.State + "&code=synthetic-code"
	if _, err := f.Finish(ctx, "other", a.State, callback); !errors.Is(err, ErrState) || calls != 0 {
		t.Fatal("foreign session accepted")
	}
	account, err := f.Finish(ctx, "synthetic", a.State, callback)
	if err != nil || account.Provider != "google-ultra" {
		t.Fatal("login failed", err)
	}
	if _, err := f.Finish(ctx, "synthetic", a.State, callback); !errors.Is(err, ErrState) {
		t.Fatal("replayed login")
	}
	for range 2 {
		cred, err := f.accounts.Prepare(ctx, account.ID, client.Refresh)
		if err != nil || cred.AccountID != "synthetic-id" || cred.AccessToken != "new-access" || cred.RefreshToken != "new-refresh" || calls != 3 {
			t.Fatal("rotation not persisted", calls, err)
		}
	}
}
