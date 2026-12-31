package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/storage/db"
)

func sessionDigest(userID, groupID int64, session string) [32]byte {
	// Preserve existing upstream session/cache IDs in the former default pool.
	if groupID == groups.LegacyID {
		return sha256.Sum256([]byte(fmt.Sprintf("%d:%s", userID, session)))
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", userID, groupID, session)))
}

// derivedDigest hashes stickiness preferences in a namespace explicit session digests cannot produce:
// explicit inputs always begin with a numeric user ID.
func derivedDigest(userID, groupID int64, session string) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("derived:%d:%d:%s", userID, groupID, session)))
}

func sessionBinding(ctx context.Context, q *db.Queries, params db.ListSessionAffinitiesParams, scope string) (*db.ListSessionAffinitiesRow, error) {
	bindings, err := q.ListSessionAffinities(ctx, params)
	if err != nil {
		return nil, err
	}
	for i := range bindings {
		if bindings[i].Provider == scope {
			return &bindings[i], nil
		}
	}
	if scope == "auto" && len(bindings) > 0 {
		// Multiple legacy bindings can represent different upstream identities.
		if len(bindings) != 1 {
			return nil, ErrAffinityUnavailable
		}
		return &bindings[0], nil
	}
	return nil, nil
}

type sessionMatch struct {
	session string
	digest  [32]byte
	derived bool
	binding *db.ListSessionAffinitiesRow
}

// CountTokens reads the same binding as generation, without creating or renewing it.
func lookupSession(ctx context.Context, q *db.Queries, params db.ListSessionAffinitiesParams, scope, session string, hints stickyHints, sticky bool) (sessionMatch, error) {
	lookup := func(key string, derived bool) (sessionMatch, error) {
		match := sessionMatch{session: key, derived: derived}
		if key == "" {
			return match, nil
		}
		if derived {
			match.digest = derivedDigest(params.UserID, params.GroupID, key)
		} else {
			match.digest = sessionDigest(params.UserID, params.GroupID, key)
		}
		params.SessionHash = match.digest[:]
		binding, err := sessionBinding(ctx, q, params, scope)
		if derived && errors.Is(err, ErrAffinityUnavailable) {
			return match, nil
		}
		match.binding = binding
		return match, err
	}
	// Existing raw metadata takes precedence, even after opting in to normalization.
	raw, err := lookup(session, false)
	if err != nil || raw.binding != nil || hints.Session == "" || session != "" && !hints.Replace {
		return raw, err
	}
	if hints.Derived && !sticky {
		return raw, nil
	}
	normalized, err := lookup(hints.Session, hints.Derived)
	// A normalized Claude binding survives opt-out until the conversation expires.
	if err != nil || sticky || normalized.binding != nil {
		return normalized, err
	}
	return raw, nil
}

type affinityMode uint8

const (
	pinnedAffinity affinityMode = iota
	portableAffinity
	continuationAffinity
)

// Inspect the blocks while the decoder has a view of the original JSON.
// Keeping content as RawMessage would copy every inline image for routing.
type affinityContent struct {
	present, opaque bool
}

func (c *affinityContent) UnmarshalJSON(raw []byte) error {
	*c = affinityContent{}
	if raw[0] == '"' {
		c.present = len(raw) > 2
		return nil
	}
	var blocks []struct {
		Type             string          `json:"type"`
		Signature        json.RawMessage `json:"signature"`
		ThoughtSignature json.RawMessage `json:"thoughtSignature"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	c.present = len(blocks) > 0
	for _, block := range blocks {
		if block.Type == "thinking" || block.Type == "redacted_thinking" || block.Type == "compaction" || len(block.Signature) > 0 || len(block.ThoughtSignature) > 0 {
			c.opaque = true
			break
		}
	}
	return nil
}

// A complete portable transcript can change models; opaque provider state must
// stay on its original account even when readable history accompanies it.
func requestAffinity(input map[string]json.RawMessage, kind Kind) affinityMode {
	for _, key := range []string{"previous_response_id", "conversation", "cachedContent", "container"} {
		if value := input[key]; len(value) > 0 && string(value) != "null" && string(value) != `""` {
			return continuationAffinity
		}
	}
	key, role := "messages", "assistant"
	if kind == Responses || kind == Compact {
		key = "input"
	} else if kind.IsGemini() {
		key, role = "contents", "model"
	}
	var items []struct {
		Type             string            `json:"type"`
		Role             string            `json:"role"`
		EncryptedContent json.RawMessage   `json:"encrypted_content"`
		Content          affinityContent   `json:"content"`
		Parts            affinityContent   `json:"parts"`
		ToolCalls        []json.RawMessage `json:"tool_calls"`
		CallID           string            `json:"call_id"`
		Name             string            `json:"name"`
		Arguments        *string           `json:"arguments"`
	}
	if json.Unmarshal(input[key], &items) != nil {
		return pinnedAffinity
	}
	history := false
	for _, item := range items {
		if item.Type == "item_reference" || item.Type == "compaction" || item.Type == "reasoning" || len(item.EncryptedContent) > 0 && string(item.EncryptedContent) != "null" {
			return continuationAffinity
		}
		blocks := item.Content
		if kind.IsGemini() {
			blocks = item.Parts
		}
		if blocks.opaque {
			return continuationAffinity
		}
		history = history || item.Role == role && (blocks.present || len(item.ToolCalls) > 0) ||
			item.Type == "function_call" && item.CallID != "" && item.Name != "" && item.Arguments != nil
	}
	// Compaction produces provider state and must not authorize account rebinding.
	if history && kind != Compact {
		return portableAffinity
	}
	return pinnedAffinity
}
