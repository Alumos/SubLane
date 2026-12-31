package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/allocations"
	"github.com/murongg/SubLane/internal/upstream"
)

// Quota failover lets a resource group move an existing Responses conversation off an account that
// can no longer serve it (see failoverCause). Encrypted reasoning and compaction state belongs to the account that
// produced it, so the binding remembers fingerprints of every encrypted item present when it moved
// and those items are withheld from the new account on this and later turns.

// failoverCooldownSeconds separates short rate limits, which a conversation waits out on its own
// account, from long ones such as an exhausted usage window.
const failoverCooldownSeconds = 300

// failoverCause reports whether an account rejection is lasting enough to move a conversation:
// exhausted quota or allowance, a long cooldown, or an account that is disabled, needs
// reauthorization, was deleted or left the pool. Saturation and short cooldowns never move it.
func failoverCause(err error) bool {
	var quota *QuotaError
	var cooling *CoolingError
	var guard *upstream.ClaudeGuardError
	switch {
	case errors.As(err, &quota):
		return true
	case errors.As(err, &cooling):
		return cooling.RetryAfter >= failoverCooldownSeconds
	case errors.As(err, &guard) && guard.Code == "egress_blocked":
		return true
	}
	return errors.Is(err, accounts.ErrDisabled) || errors.Is(err, accounts.ErrReauthorize) || errors.Is(err, accounts.ErrNotFound) ||
		errors.Is(err, ErrAffinityUnavailable) || errors.Is(err, allocations.ErrQuota)
}

const (
	stateDigestSize = 16
	// Bounds the fingerprint column (migration 035 allows 65,536 bytes).
	foreignStateLimit = 4096
)

type stateDigest [stateDigestSize]byte

// quotaFailover is owned by one Open call; selection fills Strip for the account it leased.
type quotaFailover struct {
	// Only the first rejected Claude generation can request a replacement lease.
	retryEnabled bool
	retry        *claudeRetry
	// Movable is false when the request references provider-held state SubLane cannot replay.
	Movable bool
	// Present fingerprints encrypted items carried by the current request.
	Present []stateDigest
	// Strip lists fingerprints the leased account must not receive.
	Strip map[stateDigest]bool
}

type failoverKey struct{}

func withQuotaFailover(ctx context.Context, carrier *quotaFailover) context.Context {
	return context.WithValue(ctx, failoverKey{}, carrier)
}

func quotaFailoverFrom(ctx context.Context) *quotaFailover {
	carrier, _ := ctx.Value(failoverKey{}).(*quotaFailover)
	return carrier
}

func fingerprint(encrypted json.RawMessage) stateDigest {
	// Hash the decoded token so equivalent JSON escaping yields one fingerprint.
	value := []byte(encrypted)
	var text string
	if json.Unmarshal(encrypted, &text) == nil {
		value = []byte(text)
	}
	sum := sha256.Sum256(value)
	var digest stateDigest
	copy(digest[:], sum[:])
	return digest
}

type stateItem struct {
	Type             string          `json:"type"`
	EncryptedContent json.RawMessage `json:"encrypted_content"`
}

func (item stateItem) encrypted() bool {
	return len(item.EncryptedContent) > 0 && string(item.EncryptedContent) != "null"
}

func newQuotaFailover(input map[string]json.RawMessage, kind Kind) *quotaFailover {
	carrier := &quotaFailover{}
	for _, key := range []string{"previous_response_id", "conversation", "container"} {
		if value := input[key]; len(value) > 0 && string(value) != "null" && string(value) != `""` {
			return carrier
		}
	}
	if kind == Messages {
		// Fast path: skip unmarshaling multi-megabyte messages when no compaction/thinking markers exist.
		rawMessages := input["messages"]
		if !bytes.Contains(rawMessages, []byte("compaction")) && !bytes.Contains(rawMessages, []byte("thinking")) {
			carrier.Movable = true
			return carrier
		}
		// Claude Messages conversations can safely fail over across accounts in the same group;
		// fingerprint any thinking/redacted_thinking signatures so foreign signatures can be stripped.
		var msgs []struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(rawMessages, &msgs) == nil {
			seen := map[stateDigest]bool{}
			for _, msg := range msgs {
				if !bytes.Contains(msg.Content, []byte("compaction")) && !bytes.Contains(msg.Content, []byte("thinking")) {
					continue
				}
				var blocks []struct {
					Type      string          `json:"type"`
					Signature json.RawMessage `json:"signature"`
					Data      json.RawMessage `json:"data"`
				}
				if json.Unmarshal(msg.Content, &blocks) != nil {
					continue
				}
				for _, b := range blocks {
					if b.Type == "compaction" {
						return carrier
					}
					if b.Type == "thinking" && len(b.Signature) > 0 && string(b.Signature) != "null" {
						if d := fingerprint(b.Signature); !seen[d] {
							seen[d] = true
							carrier.Present = append(carrier.Present, d)
						}
					} else if b.Type == "redacted_thinking" && len(b.Data) > 0 && string(b.Data) != "null" {
						if d := fingerprint(b.Data); !seen[d] {
							seen[d] = true
							carrier.Present = append(carrier.Present, d)
						}
					}
				}
			}
		}
		carrier.Movable = true
		return carrier
	}
	if kind != Responses && kind != Compact {
		return carrier
	}
	var items []stateItem
	if json.Unmarshal(input["input"], &items) != nil {
		// A string input carries no provider state.
		var text string
		carrier.Movable = json.Unmarshal(input["input"], &text) == nil || len(input["input"]) == 0
		return carrier
	}
	seen := map[stateDigest]bool{}
	for _, item := range items {
		// Stored item references live on the original account and cannot be replayed elsewhere.
		if item.Type == "item_reference" {
			return carrier
		}
		if item.encrypted() {
			if digest := fingerprint(item.EncryptedContent); !seen[digest] {
				seen[digest] = true
				carrier.Present = append(carrier.Present, digest)
			}
		}
	}
	carrier.Movable = true
	return carrier
}

func decodeForeignState(raw []byte) map[stateDigest]bool {
	set := make(map[stateDigest]bool, len(raw)/stateDigestSize)
	for len(raw) >= stateDigestSize {
		var digest stateDigest
		copy(digest[:], raw[:stateDigestSize])
		set[digest] = true
		raw = raw[stateDigestSize:]
	}
	return set
}

// A count on a fallback account needs the same filtering as a conversation move,
// but only an admitted generation can store the updated fingerprints.
func (c *quotaFailover) stateForMove(stored []byte) (map[stateDigest]bool, []byte, bool) {
	if !c.Movable {
		return nil, nil, false
	}
	set := decodeForeignState(stored)
	encoded := append([]byte(nil), stored[:len(stored)-len(stored)%stateDigestSize]...)
	for _, digest := range c.Present {
		if !set[digest] {
			set[digest] = true
			encoded = append(encoded, digest[:]...)
		}
	}
	return set, encoded, len(set) <= foreignStateLimit
}

// stripForeignState removes encrypted items another account produced. Visible messages and tool
// calls stay, so the new account continues from the readable transcript.
func stripForeignState(input map[string]json.RawMessage, strip map[stateDigest]bool) error {
	if len(strip) == 0 {
		return nil
	}
	// Strip foreign Claude thinking / redacted_thinking blocks if this is a Messages payload.
	if rawMsgs, ok := input["messages"]; ok && len(rawMsgs) > 0 {
		var msgs []map[string]json.RawMessage
		if json.Unmarshal(rawMsgs, &msgs) == nil {
			changed := false
			turns := msgs[:0]
			for _, msg := range msgs {
				var blocks []json.RawMessage
				if json.Unmarshal(msg["content"], &blocks) != nil {
					turns = append(turns, msg)
					continue
				}
				kept := blocks[:0]
				for _, raw := range blocks {
					var b struct {
						Type      string          `json:"type"`
						Signature json.RawMessage `json:"signature"`
						Data      json.RawMessage `json:"data"`
					}
					if json.Unmarshal(raw, &b) == nil {
						if b.Type == "thinking" && len(b.Signature) > 0 && strip[fingerprint(b.Signature)] {
							changed = true
							continue
						}
						if b.Type == "redacted_thinking" && len(b.Data) > 0 && strip[fingerprint(b.Data)] {
							changed = true
							continue
						}
					}
					kept = append(kept, raw)
				}
				if len(kept) != len(blocks) {
					// A thinking-only assistant turn would become invalid empty content.
					if len(kept) == 0 {
						var role string
						if json.Unmarshal(msg["role"], &role) == nil && role == "assistant" {
							continue
						}
					}
					msg["content"], _ = json.Marshal(kept)
				}
				turns = append(turns, msg)
			}
			if changed {
				input["messages"], _ = json.Marshal(turns)
			}
		}
	}
	var items []json.RawMessage
	if json.Unmarshal(input["input"], &items) != nil {
		return nil
	}
	kept := items[:0]
	for _, raw := range items {
		var item stateItem
		if json.Unmarshal(raw, &item) == nil && item.encrypted() && strip[fingerprint(item.EncryptedContent)] {
			continue
		}
		kept = append(kept, raw)
	}
	if len(kept) == len(items) {
		return nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	input["input"] = encoded
	return nil
}
