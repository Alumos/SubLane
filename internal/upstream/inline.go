package upstream

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// The Codex executor rewrites and retains several versions of a request.
// Only user image URLs are opaque to those rewrites. Keep them in the original
// buffer until the transport writes the final JSON, after all policy checks.
type inlineImages struct {
	prefix string
	values [][]byte
	extra  int64
}

func (images *inlineImages) marker(i int) []byte {
	return []byte(images.prefix + strconv.Itoa(i) + `"`)
}

func (images *inlineImages) split(raw []byte, format translator.Format) []byte {
	// Gate on the whole request so batches of smaller images benefit too.
	if len(raw) < 64<<10 || !bytes.Contains(raw, []byte("data:image/")) || !json.Valid(raw) {
		return raw
	}
	key, kind, path := "input", "input_image", "image_url"
	if format == translator.FormatOpenAI {
		key, kind, path = "messages", "image_url", "image_url.url"
	}
	items := gjson.ParseBytes(raw).Get(key)
	if !items.IsArray() {
		return raw
	}
	var out bytes.Buffer
	offset := 0
	items.ForEach(func(_, msg gjson.Result) bool {
		content := msg.Get("content")
		if msg.Get("role").Str != "user" || !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str != kind {
				return true
			}
			url := part.Get(path)
			if len(url.Raw) < 1024 || !strings.HasPrefix(url.Str, "data:image/") || !strings.Contains(url.Str, ";base64,") || strings.ContainsAny(url.Raw, `\<>&`) {
				return true
			}
			if images.prefix == "" {
				images.prefix = `"data:image/png;base64,` + rand.Text()
			}
			marker := images.marker(len(images.values))
			end := url.Index + len(url.Raw)
			out.Write(raw[offset:url.Index])
			out.Write(marker)
			images.values = append(images.values, raw[url.Index:end])
			images.extra += int64(len(url.Raw) - len(marker))
			offset = end
			return true
		})
		return true
	})
	if offset == 0 {
		return raw
	}
	out.Write(raw[offset:])
	return out.Bytes()
}

func (images *inlineImages) restore(r *http.Request, limit int64) (*http.Request, error) {
	defer r.Body.Close()
	if r.Header.Get("Content-Encoding") != "" {
		return nil, ErrInput
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	size := int64(len(data)) + images.extra
	// Fail closed if an SDK change drops, duplicates or reorders a marker.
	if size > limit || bytes.Count(data, []byte(images.prefix)) != len(images.values) {
		return nil, ErrInput
	}
	parts := make([]io.Reader, 0, len(images.values)*2+1)
	for i, value := range images.values {
		before, after, found := bytes.Cut(data, images.marker(i))
		if !found {
			return nil, ErrInput
		}
		parts = append(parts, bytes.NewReader(before), bytes.NewReader(value))
		data = after
	}
	parts = append(parts, bytes.NewReader(data))
	req := r.Clone(r.Context())
	req.Body = io.NopCloser(io.MultiReader(parts...))
	req.GetBody = nil
	req.ContentLength = size
	req.Header.Del("Content-Length")
	return req, nil
}
