package accounts

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode"
)

// Credential is internal secret material. HTTP responses must use Account instead.
type Credential struct {
	BaseURL     string `json:"base_url,omitempty"`
	APIPlatform string `json:"api_platform,omitempty"`
	APIProtocol string `json:"api_protocol,omitempty"`
	ProxyURL    string `json:"-"`
	// Profile is the account's pinned client fingerprint; it is stored on the account, not the credential.
	Profile ClientProfile `json:"-"`
	// Identity is the account\'s opt-in identity hardening; it is stored on the account.
	Identity     ClientIdentity             `json:"-"`
	Provider     string                     `json:"provider,omitempty"`
	Metadata     map[string]json.RawMessage `json:"metadata,omitempty"`
	AccessToken  string                     `json:"access_token"`
	RefreshToken string                     `json:"refresh_token"`
	IDToken      string                     `json:"id_token,omitempty"`
	AccountID    string                     `json:"account_id"`
	Email        string                     `json:"email,omitempty"`
	Plan         string                     `json:"plan,omitempty"`
	ExpiresAt    int64                      `json:"expires_at"`
	// Keep rejection with the encrypted token so a restart cannot make it eligible for fallback.
	Rejected bool `json:"access_token_rejected,omitempty"`
}

func (c Credential) Kind() string {
	if c.Provider == "" {
		return "codex"
	}
	return c.Provider
}

func ValidProvider(provider string) bool {
	return SubscriptionProvider(provider) || provider == "openai"
}

func SubscriptionProvider(provider string) bool {
	return provider == "codex" || provider == "claude" || provider == "antigravity" || provider == "xai" || provider == "copilot" || provider == "google-ultra"
}

func ParseCredential(raw []byte) (Credential, error) { return ParseFor("codex", raw) }

func ParseFor(provider string, raw []byte) (Credential, error) {
	if provider == "" {
		provider = "codex"
	}
	// These providers require a verified login to establish the account identity and private grant.
	if !ValidProvider(provider) || provider == "copilot" || provider == "google-ultra" {
		return Credential{}, ErrInput
	}
	if provider == "openai" {
		return parseAPIKey(raw)
	}
	parsed, err := parseAccountObject(provider, raw, false)
	if err != nil {
		return Credential{}, err
	}
	return parsed.Credential, nil
}

func (c Credential) validate() error {
	if !ValidProvider(c.Kind()) || !validToken(c.AccessToken) || (c.Kind() != "openai" && !validToken(c.RefreshToken)) || len(c.IDToken) > 16384 || c.AccountID == "" || len(c.AccountID) > 256 || len(c.Email) > 320 || len(c.Plan) > 64 || c.ExpiresAt < 0 {
		return ErrInput
	}
	if c.Kind() == "openai" {
		endpoint, err := normalizeBaseURL(c.BaseURL)
		if err != nil || endpoint != c.BaseURL || c.RefreshToken != "" || c.ExpiresAt != 0 || c.IDToken != "" || len(c.Metadata) != 0 {
			return ErrInput
		}
		if _, err := normalizeAPIConfig(c.BaseURL, c.APIPlatform, c.APIProtocol); err != nil {
			return err
		}
	} else if c.BaseURL != "" || c.APIPlatform != "" || c.APIProtocol != "" {
		return ErrInput
	}
	for _, value := range []string{c.AccountID, c.Email, c.Plan} {
		if strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return ErrInput
		}
	}
	if c.Kind() == "codex" {
		id, access := tokenClaims(c.IDToken), tokenClaims(c.AccessToken)
		for _, token := range []claims{id, access} {
			for _, value := range []string{token.UserID, token.UserAlias, token.Subject} {
				if len(value) > 256 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
					return ErrInput
				}
			}
			if token.AccountID != "" && token.AccountID != c.AccountID {
				return ErrIdentity
			}
			if token.UserAlias != "" && token.UserAlias != token.UserID {
				return ErrIdentity
			}
		}
		if id.UserID != "" && access.UserID != "" && id.UserID != access.UserID {
			return ErrIdentity
		}
		if id.Subject != "" && access.Subject != "" && id.Subject != access.Subject {
			return ErrIdentity
		}
	}
	return nil
}

func validToken(value string) bool {
	return value != "" && len(value) <= 16384 && strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

type claims struct {
	AccountID, UserID, UserAlias, Email, Plan, Subject string
	Expiry                                             int64
}

func tokenClaims(token string) claims {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(raw) > 16384 {
		return claims{}
	}
	var payload struct {
		Email   string `json:"email"`
		Subject string `json:"sub"`
		Expiry  int64  `json:"exp"`
		Profile struct {
			Email string `json:"email"`
		} `json:"https://api.openai.com/profile"`
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
			UserID    string `json:"chatgpt_user_id"`
			User      string `json:"user_id"`
			Plan      string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return claims{}
	}
	if payload.Email == "" {
		payload.Email = payload.Profile.Email
	}
	if payload.Auth.UserID == "" {
		payload.Auth.UserID = payload.Auth.User
	}
	return claims{Subject: payload.Subject, AccountID: payload.Auth.AccountID, UserID: payload.Auth.UserID, UserAlias: payload.Auth.User, Email: payload.Email, Plan: payload.Auth.Plan, Expiry: payload.Expiry}
}

func validMetadata(value string) bool {
	return len(value) <= 1024 && strings.IndexFunc(value, unicode.IsControl) < 0
}
