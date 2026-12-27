package upstream

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/murongg/SubLane/internal/accounts"
)

const ultraTokenURL = "https://oauth2.googleapis.com/token"

type ultraDevice struct {
	JWK   map[string]string `json:"jwk"`
	Nonce string            `json:"nonce,omitempty"`
}

func (d ultraDevice) proof() (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(d.JWK["d"])
	if err != nil {
		return "", accounts.ErrReauthorize
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return "", accounts.ErrReauthorize
	}
	claims := jwt.MapClaims{"htm": http.MethodPost, "htu": ultraTokenURL, "iat": time.Now().Unix(), "jti": rand.Text()}
	if d.Nonce != "" {
		claims["nonce"] = d.Nonce
	}
	proof := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	proof.Header["typ"] = "dpop+jwt"
	// Construct the public JWK explicitly. Copying the stored JWK would disclose the private scalar.
	proof.Header["jwk"] = map[string]string{"kty": "EC", "crv": "P-256", "x": d.JWK["x"], "y": d.JWK["y"]}
	signed, err := proof.SignedString(key)
	if err != nil {
		return "", ErrUpstream
	}
	return signed, nil
}

// Refresh directly so neither the SDK manager nor execution auth receives a refresh token.
func (c *Client) refreshUltra(ctx context.Context, old accounts.Credential) (accounts.Credential, error) {
	if !c.UltraEnabled() {
		return accounts.Credential{}, accounts.ErrProviderDisabled
	}
	var device ultraDevice
	if json.Unmarshal(old.Metadata["dpop"], &device) != nil || old.RefreshToken == "" {
		return accounts.Credential{}, accounts.ErrReauthorize
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ultra.ClientID}, "client_secret": {c.ultra.ClientSecret}, "refresh_token": {old.RefreshToken}}
	for attempt := 0; attempt < 2; attempt++ {
		proof, err := device.proof()
		if err != nil {
			return accounts.Credential{}, err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ultraTokenURL, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("DPoP", proof)
		res, err := c.http.Do(req)
		if err != nil {
			return accounts.Credential{}, ErrUpstream
		}
		raw, err := readBounded(res.Body, 256<<10)
		res.Body.Close()
		if err != nil {
			return accounts.Credential{}, ErrResponse
		}
		var token struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			Expires int64  `json:"expires_in"`
			Error   string `json:"error"`
		}
		decodeErr := json.Unmarshal(raw, &token)
		nonce := strings.TrimSpace(res.Header.Get("DPoP-Nonce"))
		if len(nonce) > 4096 {
			return accounts.Credential{}, ErrResponse
		}
		if nonce != "" {
			device.Nonce = nonce
		}
		if res.StatusCode != http.StatusOK {
			if attempt == 0 && res.StatusCode == 400 && decodeErr == nil && token.Error == "use_dpop_nonce" && nonce != "" {
				continue
			}
			return accounts.Credential{}, tokenResponseFailure(res.StatusCode, res.Header, raw)
		}
		if decodeErr != nil || token.Error != "" || token.Access == "" || token.Expires <= 0 || token.Expires > 366*86400 {
			return accounts.Credential{}, ErrResponse
		}
		old.AccessToken = token.Access
		old.ExpiresAt = time.Now().Unix() + token.Expires
		if token.Refresh != "" {
			old.RefreshToken = token.Refresh
		}
		saved, _ := json.Marshal(device)
		old.Metadata = map[string]json.RawMessage{"dpop": saved}
		return old, nil
	}
	return accounts.Credential{}, ErrUpstream
}
