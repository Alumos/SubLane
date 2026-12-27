package upstream

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexInlineImagesBypassTranslation(t *testing.T) {
	first := "data:image/png;base64," + strings.Repeat("A", 256<<10)
	second := "data:image/jpeg;base64," + strings.Repeat("B", 16<<10)
	for _, format := range []translator.Format{translator.FormatOpenAIResponse, translator.FormatOpenAI} {
		t.Run(format.String(), func(t *testing.T) {
			forwarded := 0
			client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
				forwarded++
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				var request struct {
					Input []struct {
						Content []struct {
							Image string `json:"image_url"`
						}
					}
				}
				if err != nil || r.ContentLength != int64(len(data)) || json.Unmarshal(data, &request) != nil || len(request.Input) != 1 || len(request.Input[0].Content) != 2 || request.Input[0].Content[0].Image != first || request.Input[0].Content[1].Image != second {
					t.Error("inline image order, values or length changed")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"synthetic\",\"output\":[]}}\n\n"))}, nil
			}))
			defer client.Close()
			registry := client.registry
			client.registry = translator.NewRegistry()
			client.registry.Register(format, translator.FormatCodex, func(model string, body []byte, stream bool) ([]byte, error) {
				if len(body) > 4096 {
					t.Errorf("translator received %d bytes for two image references", len(body))
				}
				return registry.TranslateRequest(format, translator.FormatCodex, model, body, stream), nil
			}, translator.ResponseTransform{})
			raw := []byte(`{"model":"synthetic-model","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + first + `"},{"type":"input_image","image_url":"` + second + `"}]}]}`)
			if format == translator.FormatOpenAI {
				raw = []byte(`{"model":"synthetic-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + first + `"}},{"type":"image_url","image_url":{"url":"` + second + `"}}]}]}`)
			}
			cred := accounts.Credential{AccountID: "synthetic", AccessToken: "synthetic"}
			stream, err := client.execute(t.Context(), cred, raw, nil, format, false)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, stream.Body)
			stream.Body.Close()
			if forwarded != 1 {
				t.Fatal("request not forwarded")
			}
			client.maxRequestBody = int64(len(raw))
			if _, err := client.execute(t.Context(), cred, raw, nil, format, false); err != ErrInput || forwarded != 1 {
				t.Fatal("expanded request bypassed limit", err)
			}
		})
	}
}

func TestInlineImagesRejectChangedReferences(t *testing.T) {
	url := "data:image/png;base64," + strings.Repeat("A", 64<<10)
	raw := []byte(`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"` + url + `"},{"type":"input_image","image_url":"` + url + `"}]}]}`)
	var images inlineImages
	small := string(images.split(raw, translator.FormatOpenAIResponse))
	if len(small) > 1024 {
		t.Fatal("inline data still present")
	}
	first, second := string(images.marker(0)), string(images.marker(1))
	for _, changed := range []string{
		strings.Replace(small, first, `""`, 1),
		strings.Replace(small, first, second, 1),
		strings.NewReplacer(first, second, second, first).Replace(small),
		small + " ",
	} {
		req := httptest.NewRequest("POST", "/responses", strings.NewReader(changed))
		if _, err := images.restore(req, int64(len(raw))); err != ErrInput {
			t.Error("accepted changed or oversized request", err)
		}
	}
}
