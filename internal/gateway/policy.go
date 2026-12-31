package gateway

import (
	"context"
	"database/sql"
	"errors"

	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/upstream"
)

var ErrModelNotAllowed = errors.New("model_not_allowed")

func (s *Service) modelPolicy(ctx context.Context, userID, groupID int64) (groups.ModelPolicy, error) {
	tx, err := s.db.BeginTx(storage.WithReadOnlyTx(ctx), nil)
	if err != nil {
		return groups.ModelPolicy{}, err
	}
	defer tx.Rollback()
	if _, err := s.queries.WithTx(tx).GetTenantGroup(ctx, db.GetTenantGroupParams{ID: groupID, TenantID: s.tenantID}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return groups.ModelPolicy{}, groups.ErrUnavailable
		}
		return groups.ModelPolicy{}, err
	}
	policy, err := groups.ReadPolicy(ctx, s.queries.WithTx(tx), userID, groupID)
	if err != nil {
		return policy, err
	}
	return policy, tx.Commit()
}
func policyHasProvider(policy groups.ModelPolicy, provider string) bool {
	if !policy.AllowsProvider(provider) {
		return false
	}
	if !policy.Restricted {
		return true
	}
	for _, model := range policy.Models {
		scope, _ := groups.SplitModel(model)
		if scope == "" || scope == provider {
			return true
		}
	}
	return false
}

// AuthorizeModel also covers local WebSocket prewarm, which does not execute an upstream request.
func (s *Service) AuthorizeModel(ctx context.Context, userID, groupID int64, model string) error {
	_, err := s.authorizeModelPolicy(ctx, userID, groupID, model)
	return err
}

func (s *Service) authorizeModelPolicy(ctx context.Context, userID, groupID int64, model string) (groups.ModelPolicy, error) {
	_, native := groups.SplitModel(model)
	if native == "" || len(native) > 128 {
		return groups.ModelPolicy{}, upstream.ErrInput
	}
	policy, err := s.modelPolicy(ctx, userID, groupID)
	if err != nil {
		return groups.ModelPolicy{}, err
	}
	if !policy.Allows(model) {
		return groups.ModelPolicy{}, ErrModelNotAllowed
	}
	return policy, nil
}
