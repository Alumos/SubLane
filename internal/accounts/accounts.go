package accounts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/maphash"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/murongg/SubLane/internal/audit"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/vault"
)

var (
	ErrAllocated        = errors.New("allocation_pool_locked")
	ErrInput            = errors.New("invalid_account_input")
	ErrDuplicate        = errors.New("account_exists")
	ErrIdentity         = errors.New("account_identity_mismatch")
	ErrNotFound         = errors.New("account_not_found")
	ErrDisabled         = errors.New("account_disabled")
	ErrProviderDisabled = errors.New("provider_disabled")
	ErrReauthorize      = errors.New("account_reauthorization_required")
	ErrRefresh          = errors.New("account_refresh_failed")
	ErrLimit            = errors.New("account_limit")
)

type Account struct {
	BaseURL        string `json:"base_url,omitempty"`
	APIPlatform    string `json:"api_platform,omitempty"`
	APIProtocol    string `json:"api_protocol,omitempty"`
	GroupCount     *int64 `json:"group_count,omitempty"`
	ProxyID        string `json:"proxy_id,omitempty"`
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Name           string `json:"name"`
	Category       string `json:"category"`
	SortOrder      int64  `json:"sort_order"`
	Email          string `json:"email"`
	Plan           string `json:"plan"`
	Enabled        bool   `json:"enabled"`
	Status         string `json:"status"`
	ExpiresAt      int64  `json:"expires_at"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
	MaxConcurrency int64  `json:"max_concurrency"`
}

type Service struct {
	db            *sql.DB
	queries       *db.Queries
	vault         *vault.Vault
	tenantID      int64
	now           func() time.Time
	codexOnly     bool
	ultraEnabled  bool
	refreshes     map[string]refreshState
	proxyResolver func(ctx context.Context, proxyID, rawAddress string) (string, error)
	proxyRemover  func(ctx context.Context, proxyID string)
	// Refresh and administrator mutations share one owner; no network IO holds this lock.
	mu sync.Mutex

	// In-memory cache for workspace ClaudeAntiBan config to avoid repeated DB queries on hot path.
	antiBanMu     sync.RWMutex
	antiBanLoaded bool
	antiBanCache  ClaudeAntiBanConfig

	// Ciphertext-verified decryption caches eliminate redundant AES-GCM open + JSON/JWT/proxy
	// parsing on hot paths while remaining automatically consistent if rows change externally.
	decMu      sync.RWMutex
	credCache  map[string]cachedCredential
	proxyCache map[string]cachedProxy
}

type cachedCredential struct {
	hash      uint64
	length    int
	provider  string
	accountID string
	cred      Credential
}

type cachedProxy struct {
	hash   uint64
	length int
	raw    string
}

var accountCipherHashSeed = maphash.MakeSeed()

func hashCiphertext(data []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(accountCipherHashSeed)
	_, _ = h.Write(data)
	return h.Sum64()
}

var (
	sharedAccountLocksMu sync.Mutex
	sharedAccountLocks   = map[string]*sync.Mutex{}
)

func (s *Service) accountLock(id string) *sync.Mutex {
	sharedAccountLocksMu.Lock()
	defer sharedAccountLocksMu.Unlock()
	mu := sharedAccountLocks[id]
	if mu == nil {
		mu = &sync.Mutex{}
		sharedAccountLocks[id] = mu
	}
	return mu
}

// ClientProfileOf reads an account's stored ClientProfile without acquiring the workspace mutex or
// decrypting credentials, making it safe for hot-path egress region evaluation.
func (s *Service) ClientProfileOf(ctx context.Context, id string) (ClientProfile, error) {
	row, err := s.get(ctx, id)
	if err != nil {
		return ClientProfile{}, err
	}
	return decodeProfile(row.ClientProfile), nil
}

// SetProxyRuntime installs optional runtime hooks for resolving mihomo:// proxy nodes into local
// dialable loopback SOCKS5 endpoints and removing listeners when nodes are deleted or replaced.
func (s *Service) SetProxyRuntime(
	resolver func(ctx context.Context, proxyID, rawAddress string) (string, error),
	remover func(ctx context.Context, proxyID string),
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proxyResolver = resolver
	s.proxyRemover = remover
}

// RestrictToCodex is set during runtime construction, before the service handles requests.
func (s *Service) RestrictToCodex() { s.codexOnly = true }

// EnableUltra is set at startup only when the complete OAuth client is available.
func (s *Service) EnableUltra() { s.ultraEnabled = true }

func (s *Service) ProviderEnabled(provider string) bool {
	if provider == "google-ultra" && !s.ultraEnabled {
		return false
	}
	return !s.codexOnly || provider == "codex"
}

func New(connection *sql.DB, cipher *vault.Vault) *Service {
	return NewForTenant(connection, cipher, 1)
}

func NewForTenant(connection *sql.DB, cipher *vault.Vault, tenantID int64) *Service {
	return &Service{db: connection, queries: db.New(connection), vault: cipher, tenantID: tenantID, now: time.Now}
}

func (s *Service) List(ctx context.Context) ([]Account, error) {
	rows, err := s.queries.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return nil, err
	}
	result := make([]Account, 0, len(rows))
	for _, row := range rows {
		account := Account{ID: row.ID, Provider: row.Provider, Name: row.Name, Category: row.Category, SortOrder: row.SortOrder, Email: row.Email, Plan: row.Plan, Enabled: row.Enabled, Status: row.Status, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, MaxConcurrency: row.MaxConcurrency, GroupCount: &row.GroupCount}
		if row.ProxyID != nil {
			account.ProxyID = *row.ProxyID
		}
		if row.Provider == "openai" {
			stored, err := s.get(ctx, row.ID)
			if err != nil {
				return nil, err
			}
			credential, err := s.decrypt(stored)
			if err != nil {
				return nil, err
			}
			account = apiMetadata(account, credential)
		}
		result = append(result, account)
	}
	return result, nil
}

func (s *Service) Import(ctx context.Context, name string, raw []byte, replaceID string) (Account, error) {
	return s.ImportProvider(ctx, "codex", name, raw, replaceID)
}
func (s *Service) ImportProvider(ctx context.Context, provider, name string, raw []byte, replaceID string) (Account, error) {
	return s.ImportProviderWithProxy(ctx, provider, name, raw, replaceID, "")
}
func (s *Service) ImportProviderWithProxy(ctx context.Context, provider, name string, raw []byte, replaceID, proxyID string) (Account, error) {
	account, _, err := s.ImportProviderWithRefresher(ctx, provider, name, raw, replaceID, proxyID, nil)
	return account, err
}

// ImportProviderWithRefresher imports a credential from Codex CLI, CPA, or Sub2API JSON.
// For subscription providers, if refresh_token is valid but access_token or account_id is
// missing and refresh is provided, it resolves the bound proxy and executes a one-shot
// OAuth refresh outside locks/transactions to complete the credential before persisting.
func (s *Service) ImportProviderWithRefresher(
	ctx context.Context,
	provider, name string,
	raw []byte,
	replaceID, proxyID string,
	refresh func(context.Context, Credential) (Credential, error),
) (Account, bool, error) {
	if provider != "" && !s.ProviderEnabled(provider) {
		return Account{}, false, ErrProviderDisabled
	}
	if provider == "openai" {
		credential, err := ParseFor(provider, raw)
		if err != nil {
			return Account{}, false, err
		}
		account, err := s.save(ctx, name, credential, replaceID, proxyID, "unverified")
		return account, false, err
	}
	parsed, err := ParseImport(provider, raw)
	if err != nil {
		return Account{}, false, err
	}
	return s.SaveParsedImport(ctx, name, parsed, replaceID, proxyID, refresh)
}

// SaveParsedImport completes (when NeedsRefresh is set) and persists a ParsedImport.
func (s *Service) SaveParsedImport(
	ctx context.Context,
	name string,
	parsed ParsedImport,
	replaceID, proxyID string,
	refresh func(context.Context, Credential) (Credential, error),
) (Account, bool, error) {
	if !s.ProviderEnabled(parsed.Provider) {
		return Account{}, false, ErrProviderDisabled
	}
	if name == "" && replaceID == "" {
		name = parsed.Name
	}
	if _, err := NormalizeName(name); err != nil {
		return Account{}, false, err
	}
	credential := parsed.Credential
	status := "unverified"
	refreshed := false
	if parsed.NeedsRefresh {
		if refresh == nil {
			return Account{}, false, ErrInput
		}
		effectiveProxyID := proxyID
		if replaceID != "" {
			existing, err := s.Get(ctx, replaceID)
			if err != nil {
				return Account{}, false, err
			}
			if existing.Provider != parsed.Provider {
				return Account{}, false, ErrIdentity
			}
			if proxyID != "" && proxyID != existing.ProxyID {
				return Account{}, false, ErrProxyInput
			}
			effectiveProxyID = existing.ProxyID
		}
		proxyURL, err := s.ProxyURL(ctx, effectiveProxyID)
		if err != nil {
			return Account{}, false, err
		}
		partial := credential
		partial.ProxyURL = proxyURL
		completed, err := refresh(ctx, partial)
		if err != nil {
			return Account{}, false, err
		}
		credential = mergeCompletedImport(partial, completed)
		if err := credential.validate(); err != nil {
			return Account{}, false, err
		}
		status = "ready"
		refreshed = true
	}
	account, err := s.save(ctx, name, credential, replaceID, proxyID, status)
	return account, refreshed, err
}

func (s *Service) Authorize(ctx context.Context, name string, credential Credential, replaceID string) (Account, error) {
	return s.AuthorizeWithProxy(ctx, name, credential, replaceID, "")
}

func (s *Service) AuthorizeWithProxy(ctx context.Context, name string, credential Credential, replaceID, proxyID string) (Account, error) {
	return s.save(ctx, name, credential, replaceID, proxyID, "ready")
}

func (s *Service) save(ctx context.Context, name string, credential Credential, replaceID, proxyID, status string) (Account, error) {
	if !s.ProviderEnabled(credential.Kind()) {
		return Account{}, ErrProviderDisabled
	}
	if err := credential.validate(); err != nil {
		return Account{}, err
	}
	var err error
	name, err = NormalizeName(name)
	if err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	credential.Rejected = false
	now := s.now().Unix()
	if replaceID != "" {
		row, err := s.get(ctx, replaceID)
		if err != nil {
			return Account{}, err
		}
		previous, err := s.decrypt(row)
		if err != nil {
			return Account{}, err
		}
		if row.Provider == "openai" && credential.Kind() == "openai" {
			// Key rotation retains affinity, but endpoint changes would rebind existing conversations.
			if previous.BaseURL != credential.BaseURL {
				return Account{}, ErrIdentity
			}
			if credential.APIPlatform == "" && credential.APIProtocol == "" {
				credential.APIPlatform, credential.APIProtocol = previous.APIPlatform, previous.APIProtocol
			}
			if previous.APIConfig() != credential.APIConfig() {
				return Account{}, ErrIdentity
			}
			credential.AccountID = previous.AccountID
		}
		// Existing continuations must never be rebound to a different upstream identity.
		if !sameIdentity(previous, credential) {
			return Account{}, ErrIdentity
		}
		if proxyID != "" && (row.ProxyID == nil || *row.ProxyID != proxyID) {
			return Account{}, ErrProxyInput
		}
		if credential.Kind() == "claude" {
			credential, _, err = prepareClaudeIdentity(credential, claudeDeviceID(previous.Metadata))
			if err != nil {
				return Account{}, err
			}
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return Account{}, err
		}
		defer tx.Rollback()
		q := s.queries.WithTx(tx)
		if err := s.checkDuplicate(ctx, q, credential, replaceID); err != nil {
			return Account{}, err
		}
		if err := s.persist(ctx, q, replaceID, credential, status); err != nil {
			return Account{}, err
		}
		if err := q.InvalidateAccountCatalog(ctx, replaceID); err != nil {
			return Account{}, err
		}
		if err := audit.Record(ctx, q, "account.authorize", "account", replaceID); err != nil {
			return Account{}, err
		}
		if err := tx.Commit(); err != nil {
			return Account{}, err
		}
		delete(s.refreshes, replaceID)
		row.Email, row.Plan, row.Status, row.ExpiresAt, row.UpdatedAt = credential.Email, credential.Plan, status, credential.ExpiresAt, now
		result := metadata(row)
		if credential.Kind() == "openai" {
			result = apiMetadata(result, credential)
		}
		return result, nil
	}
	credential, _, err = prepareClaudeIdentity(credential, "")
	if err != nil {
		return Account{}, err
	}
	random := make([]byte, 16)
	_, _ = rand.Read(random)
	id := hex.EncodeToString(random)
	plaintext, err := json.Marshal(credential)
	if err != nil {
		return Account{}, err
	}
	encrypted, err := s.vault.Seal(id, plaintext)
	if err != nil {
		return Account{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	queries := s.queries.WithTx(tx)
	if err := s.checkDuplicate(ctx, queries, credential, ""); err != nil {
		return Account{}, err
	}
	var selectedProxy *string
	if proxyID != "" {
		if _, err := queries.GetProxy(ctx, db.GetProxyParams{ID: proxyID, TenantID: s.tenantID}); errors.Is(err, sql.ErrNoRows) {
			return Account{}, ErrProxyNotFound
		} else if err != nil {
			return Account{}, err
		}
		selectedProxy = &proxyID
	}
	count, err := queries.CountAccounts(ctx, s.tenantID)
	if err != nil {
		return Account{}, err
	}
	if count >= 100 {
		return Account{}, ErrLimit
	}
	n, err := queries.CreateAccount(ctx, db.CreateAccountParams{ID: id, TenantID: s.tenantID, Provider: credential.Kind(), Name: name, AccountID: credential.identity(), Email: credential.Email, Plan: credential.Plan, Status: status, Credential: encrypted, ExpiresAt: credential.ExpiresAt, CreatedAt: now, UpdatedAt: now, ProxyID: selectedProxy})
	if err != nil {
		return Account{}, err
	}
	if n == 0 {
		return Account{}, ErrDuplicate
	}
	if credential.Kind() == "claude" {
		if _, err := queries.SetClientIdentity(ctx, db.SetClientIdentityParams{
			ID:              id,
			TenantID:        s.tenantID,
			FingerprintMode: "off",
			TlsFingerprint:  true,
			UpdatedAt:       now,
		}); err != nil {
			return Account{}, err
		}
	}
	if err := audit.Record(ctx, queries, "account.create", "account", id); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	result := Account{ID: id, Provider: credential.Kind(), Name: name, Email: credential.Email, Plan: credential.Plan, Enabled: true, Status: status, ExpiresAt: credential.ExpiresAt, CreatedAt: now, UpdatedAt: now, MaxConcurrency: 30, ProxyID: proxyID}
	if credential.Kind() == "openai" {
		result = apiMetadata(result, credential)
	}
	return result, nil
}

func (s *Service) SetEnabled(ctx context.Context, id string, enabled bool) (Account, error) {
	return s.Update(ctx, id, &enabled, nil)
}

func (s *Service) SetCategory(ctx context.Context, id, category string) (Account, error) {
	return s.Update(ctx, id, nil, &category)
}

// Update atomically applies enablement and/or category changes to one account with audit.
func (s *Service) Update(ctx context.Context, id string, enabled *bool, category *string) (Account, error) {
	if enabled == nil && category == nil {
		return Account{}, ErrInput
	}
	var normalizedCategory string
	if category != nil {
		var err error
		normalizedCategory, err = NormalizeCategory(*category)
		if err != nil {
			return Account{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.get(ctx, id)
	if err != nil {
		return Account{}, err
	}
	if enabled != nil && *enabled && !s.ProviderEnabled(row.Provider) {
		return Account{}, ErrProviderDisabled
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	if enabled != nil {
		if err := q.SetAccountEnabled(ctx, db.SetAccountEnabledParams{ID: id, Enabled: *enabled, UpdatedAt: now}); err != nil {
			return Account{}, err
		}
		row.Enabled = *enabled
	}
	if category != nil {
		if _, err := q.SetAccountCategory(ctx, db.SetAccountCategoryParams{ID: id, TenantID: s.tenantID, Category: normalizedCategory, UpdatedAt: now}); err != nil {
			return Account{}, err
		}
		row.Category = normalizedCategory
	}
	row.UpdatedAt = now
	if err := audit.Record(ctx, q, "account.update", "account", id); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	return s.accountMetadata(row)
}

// Reorder persists an explicit display order for subscription accounts in this workspace.
// Any omitted subscription accounts remain after orderedIDs in their existing relative order.
func (s *Service) Reorder(ctx context.Context, orderedIDs []string) ([]Account, error) {
	if len(orderedIDs) == 0 || len(orderedIDs) > 100 {
		return nil, ErrInput
	}
	seen := make(map[string]struct{}, len(orderedIDs))
	for _, id := range orderedIDs {
		if id == "" {
			return nil, ErrInput
		}
		if _, dup := seen[id]; dup {
			return nil, ErrInput
		}
		seen[id] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	rows, err := q.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]db.ListAccountsRow, len(rows))
	existingOrder := make([]string, 0, len(rows))
	for _, row := range rows {
		if SubscriptionProvider(row.Provider) {
			byID[row.ID] = row
			existingOrder = append(existingOrder, row.ID)
		}
	}
	for _, id := range orderedIDs {
		if _, ok := byID[id]; !ok {
			return nil, ErrNotFound
		}
	}
	finalOrder := make([]string, 0, len(existingOrder))
	finalOrder = append(finalOrder, orderedIDs...)
	for _, id := range existingOrder {
		if _, ok := seen[id]; !ok {
			finalOrder = append(finalOrder, id)
		}
	}
	for i, id := range finalOrder {
		targetOrder := int64(i + 1)
		if byID[id].SortOrder == targetOrder {
			continue
		}
		if _, err := q.SetAccountSortOrder(ctx, db.SetAccountSortOrderParams{
			ID:        id,
			TenantID:  s.tenantID,
			SortOrder: targetOrder,
			UpdatedAt: now,
		}); err != nil {
			return nil, err
		}
	}
	if err := audit.Record(ctx, q, "account.reorder", "account", ""); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	subscriptions := make([]Account, 0, len(finalOrder))
	for _, row := range all {
		if SubscriptionProvider(row.Provider) {
			subscriptions = append(subscriptions, row)
		}
	}
	return subscriptions, nil
}

func (s *Service) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	if _, err := q.GetAccount(ctx, db.GetAccountParams{ID: id, TenantID: s.tenantID}); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	locked, err := q.AccountHasAllocation(ctx, id)
	if err != nil {
		return err
	}
	if locked {
		return ErrAllocated
	}
	n, err := q.DeleteAccount(ctx, db.DeleteAccountParams{ID: id, TenantID: s.tenantID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := audit.Record(ctx, q, "account.delete", "account", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(s.refreshes, id)
	return nil
}

func (s *Service) persist(ctx context.Context, q *db.Queries, id string, c Credential, status string) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	encrypted, err := s.vault.Seal(id, raw)
	if err != nil {
		return err
	}
	return q.UpdateAccountCredential(ctx, db.UpdateAccountCredentialParams{ID: id, AccountID: c.identity(), Credential: encrypted, Email: c.Email, Plan: c.Plan, Status: status, ExpiresAt: c.ExpiresAt, UpdatedAt: s.now().Unix()})
}

func (s *Service) get(ctx context.Context, id string) (db.Account, error) {
	row, err := s.queries.GetAccount(ctx, db.GetAccountParams{ID: id, TenantID: s.tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrNotFound
	}
	return row, err
}

func metadata(row db.Account) Account {
	account := Account{ID: row.ID, Provider: row.Provider, Name: row.Name, Category: row.Category, SortOrder: row.SortOrder, Email: row.Email, Plan: row.Plan, Enabled: row.Enabled, Status: row.Status, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, MaxConcurrency: row.MaxConcurrency}
	if row.ProxyID != nil {
		account.ProxyID = *row.ProxyID
	}
	return account
}

func (s *Service) accountMetadata(row db.Account) (Account, error) {
	result := metadata(row)
	if row.Provider == "openai" {
		credential, err := s.decrypt(row)
		if err != nil {
			return Account{}, err
		}
		result = apiMetadata(result, credential)
	}
	return result, nil
}

func NormalizeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrInput
	}
	return name, nil
}

func NormalizeCategory(category string) (string, error) {
	category = strings.TrimSpace(category)
	if category == "" {
		return "", nil
	}
	if !utf8.ValidString(category) || utf8.RuneCountInString(category) > 32 || strings.IndexFunc(category, unicode.IsControl) >= 0 {
		return "", ErrInput
	}
	return category, nil
}

func (s *Service) Get(ctx context.Context, id string) (Account, error) {
	row, err := s.get(ctx, id)
	if err != nil {
		return Account{}, err
	}
	return s.accountMetadata(row)
}

func (s *Service) decrypt(row db.Account) (Credential, error) {
	if len(row.Credential) > 0 {
		h := hashCiphertext(row.Credential)
		s.decMu.RLock()
		if entry, ok := s.credCache[row.ID]; ok && entry.hash == h && entry.length == len(row.Credential) && entry.provider == row.Provider && entry.accountID == row.AccountID {
			s.decMu.RUnlock()
			cred := entry.cred
			if cred.Metadata != nil {
				cred.Metadata = maps.Clone(cred.Metadata)
			}
			return cred, nil
		}
		s.decMu.RUnlock()
	}
	plaintext, err := s.vault.Open(row.ID, row.Credential)
	if err != nil {
		return Credential{}, err
	}
	var credential Credential
	if json.Unmarshal(plaintext, &credential) != nil || credential.Kind() != row.Provider {
		return Credential{}, vault.ErrDecrypt
	}
	// Older rows contain the workspace ID; credential rotation upgrades only the deduplication key.
	if row.AccountID != credential.identity() && row.AccountID != credential.AccountID {
		return Credential{}, vault.ErrDecrypt
	}
	if len(row.Credential) > 0 {
		cached := credential
		if cached.Metadata != nil {
			cached.Metadata = maps.Clone(cached.Metadata)
		}
		s.decMu.Lock()
		if s.credCache == nil {
			s.credCache = make(map[string]cachedCredential, 32)
		} else if len(s.credCache) >= 512 {
			clear(s.credCache)
		}
		s.credCache[row.ID] = cachedCredential{
			hash:      hashCiphertext(row.Credential),
			length:    len(row.Credential),
			provider:  row.Provider,
			accountID: row.AccountID,
			cred:      cached,
		}
		s.decMu.Unlock()
	}
	return credential, nil
}

func (s *Service) RecordUse(ctx context.Context, id, usedToken string, accepted bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.get(ctx, id)
	if err != nil {
		return err
	}
	// Fast path: an already-ready account needs no decryption or DB write on successful use.
	if accepted && (row.Status == "ready" || row.Status == "reauth_required") {
		return nil
	}
	if !accepted && row.Status == "reauth_required" {
		return nil
	}
	credential, err := s.decrypt(row)
	if err != nil {
		return err
	}
	// Results from older in-flight requests must not overwrite a later refresh or reauthorization.
	// A late success cannot repair a refresh token that requires explicit reauthorization.
	if credential.AccessToken != usedToken || (accepted && row.Status == "reauth_required") {
		return nil
	}
	status := "reauth_required"
	if accepted {
		status = "ready"
	}
	if row.Status == status {
		return nil
	}
	return s.queries.SetAccountStatus(ctx, db.SetAccountStatusParams{ID: id, Status: status, UpdatedAt: s.now().Unix()})
}

// Verify fails startup before serving traffic if the encryption key no longer matches persisted credentials.
func (s *Service) Verify(ctx context.Context) error {
	rows, err := s.queries.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return err
	}
	for _, metadata := range rows {
		row, err := s.get(ctx, metadata.ID)
		if err != nil {
			return err
		}
		if _, err := s.decrypt(row); err != nil {
			return err
		}
	}
	proxies, err := s.queries.ListProxies(ctx, s.tenantID)
	if err != nil {
		return err
	}
	for _, proxy := range proxies {
		if _, err := s.openProxy(proxy.ID, proxy.Address); err != nil {
			return err
		}
	}
	return nil
}
