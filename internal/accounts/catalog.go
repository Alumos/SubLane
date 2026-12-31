package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/maphash"
	"slices"
	"sort"
	"sync"

	"github.com/murongg/SubLane/internal/storage/db"
)

var ErrCatalogChanged = errors.New("account_catalog_changed")

// validCatalogModelID matches ^[a-zA-Z0-9][a-zA-Z0-9._:/()+-]{0,127}$ without regexp overhead.
func validCatalogModelID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	c0 := id[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '_', ':', '/', '(', ')', '+', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// Content-addressed decoded catalog cache eliminates repeated 512 KiB JSON unmarshals and
// O(M log M) normalization on every gateway admission while staying immune to cross-instance writes.
var (
	catalogHashSeed = maphash.MakeSeed()
	catalogDecMu    sync.RWMutex
	catalogDecCache = make(map[catalogDecKey]Catalog, 128)
)

const maxDecodedCatalogCache = 512

type catalogDecKey struct {
	hash     uint64
	length   int
	revision int64
	head     uint64
	tail     uint64
}

func makeCatalogDecKey(raw []byte, revision int64) catalogDecKey {
	var h maphash.Hash
	h.SetSeed(catalogHashSeed)
	_, _ = h.Write(raw)
	var head, tail uint64
	n := len(raw)
	for i := 0; i < 8 && i < n; i++ {
		head = head<<8 | uint64(raw[i])
	}
	for i := max(0, n-8); i < n; i++ {
		tail = tail<<8 | uint64(raw[i])
	}
	return catalogDecKey{hash: h.Sum64(), length: n, revision: revision, head: head, tail: tail}
}

// UpdatedAt zero means unknown; an observed empty list is a known catalog.
type Catalog struct {
	Models       []string                     `json:"models"`
	Capabilities map[string]ModelCapabilities `json:"capabilities,omitempty"`
	HiddenModels []string                     `json:"hidden_models,omitempty"`
	UpdatedAt    int64                        `json:"updated_at"`
	Source       string                       `json:"source,omitempty"`
	Revision     int64                        `json:"-"`
}

// Visibility controls discovery lists, never the persisted set of callable models.
func (c Catalog) VisibleModels() []string {
	if len(c.HiddenModels) == 0 {
		return slices.Clone(c.Models)
	}
	hidden := make(map[string]struct{}, len(c.HiddenModels))
	for _, m := range c.HiddenModels {
		hidden[m] = struct{}{}
	}
	out := make([]string, 0, len(c.Models))
	for _, m := range c.Models {
		if _, skip := hidden[m]; !skip {
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) Catalog(ctx context.Context, id string) (Catalog, error) {
	if _, err := s.get(ctx, id); err != nil {
		return Catalog{}, err
	}
	row, err := s.queries.GetAccountCatalog(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Catalog{}, ErrNotFound
	}
	if err != nil {
		return Catalog{}, err
	}
	return DecodeCatalog(row.ModelsSnapshot, row.ModelsRevision)
}

func DecodeCatalog(raw []byte, revision int64) (Catalog, error) {
	if len(raw) == 0 {
		return Catalog{Models: []string{}, Revision: revision}, nil
	}
	// The snapshot includes bounded optional metadata for up to 512 models.
	if len(raw) > 512<<10 {
		return Catalog{}, ErrInput
	}
	key := makeCatalogDecKey(raw, revision)
	catalogDecMu.RLock()
	if cached, ok := catalogDecCache[key]; ok {
		catalogDecMu.RUnlock()
		return cached, nil
	}
	catalogDecMu.RUnlock()

	value := Catalog{Models: []string{}, Revision: revision}
	if json.Unmarshal(raw, &value) != nil || value.UpdatedAt <= 0 || value.Models == nil || len(value.Source) > 64 {
		return Catalog{}, ErrInput
	}
	models, modelSet, err := normalizedCatalog(value.Models)
	if err != nil {
		return Catalog{}, err
	}
	value.Models = models
	value.HiddenModels, err = normalizedHiddenModels(modelSet, value.HiddenModels)
	if err != nil {
		return Catalog{}, err
	}
	value.Capabilities, err = normalizedCapabilities(modelSet, value.Capabilities)
	if err != nil {
		return Catalog{}, err
	}

	catalogDecMu.Lock()
	if len(catalogDecCache) >= maxDecodedCatalogCache {
		clear(catalogDecCache)
	}
	catalogDecCache[key] = value
	catalogDecMu.Unlock()
	return value, nil
}

func normalizedHiddenModels(modelSet map[string]struct{}, hidden []string) ([]string, error) {
	if len(hidden) == 0 {
		return []string{}, nil
	}
	hidden, _, err := normalizedCatalog(hidden)
	if err != nil {
		return nil, err
	}
	for _, model := range hidden {
		if _, ok := modelSet[model]; !ok {
			return nil, ErrInput
		}
	}
	return hidden, nil
}

func normalizedCatalog(models []string) ([]string, map[string]struct{}, error) {
	if len(models) > 512 {
		return nil, nil, ErrInput
	}
	seen := make(map[string]struct{}, len(models))
	result := make([]string, 0, len(models))
	for _, id := range models {
		if !validCatalogModelID(id) {
			return nil, nil, ErrInput
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	sort.Strings(result)
	return result, seen, nil
}

func (s *Service) SaveCatalog(ctx context.Context, id string, revision int64, models []string, observedAt int64, source string, hiddenModels ...string) error {
	return s.SaveCatalogSnapshot(ctx, id, revision, Catalog{Models: models, HiddenModels: hiddenModels, UpdatedAt: observedAt, Source: source})
}

func (s *Service) SaveCatalogSnapshot(ctx context.Context, id string, revision int64, snapshot Catalog) error {
	if _, err := s.get(ctx, id); err != nil {
		return err
	}
	if snapshot.UpdatedAt <= 0 || len(snapshot.Source) > 64 {
		return ErrInput
	}
	models, modelSet, err := normalizedCatalog(snapshot.Models)
	if err != nil {
		return err
	}
	snapshot.Models = models
	snapshot.HiddenModels, err = normalizedHiddenModels(modelSet, snapshot.HiddenModels)
	if err != nil {
		return err
	}
	snapshot.Capabilities, err = normalizedCapabilities(modelSet, snapshot.Capabilities)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(raw) > 512<<10 {
		return ErrInput
	}
	// The conditional write prevents a late refresh from reviving pre-authorization or disabled data.
	changed, err := s.queries.SaveAccountCatalog(ctx, db.SaveAccountCatalogParams{ID: id, Revision: revision, Snapshot: raw, ObservedAt: snapshot.UpdatedAt})
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrCatalogChanged
	}
	return nil
}
