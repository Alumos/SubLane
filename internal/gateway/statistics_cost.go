package gateway

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"

	"github.com/murongg/SubLane/internal/pricing"
	"github.com/murongg/SubLane/internal/storage/db"
)

// KeyUsageSummary holds lifetime aggregated usage and live-priced equivalent USD cost for one API key.
type KeyUsageSummary struct {
	EstimatedCostMicroUSD int64
	Requests              int64
	InputTokens           int64
	OutputTokens          int64
	CachedTokens          int64
	HasUnpriced           bool
}

// estimateCostMicroUSD converts token counts and micro-USD-per-million rates into total micro-USD
// using exact 128-bit arithmetic with zero heap allocations so cumulative totals never overflow.
func estimateCostMicroUSD(price pricing.Price, input, output, cached int64) int64 {
	if input < 0 {
		input = 0
	}
	if output < 0 {
		output = 0
	}
	if cached < 0 {
		cached = 0
	}
	if cached > input {
		cached = input
	}
	uncached := input - cached
	var hi, lo uint64
	overflow := false
	addTerm := func(tokens, rate int64) {
		if tokens <= 0 || rate <= 0 {
			return
		}
		pHi, pLo := bits.Mul64(uint64(tokens), uint64(rate))
		var c1, c2 uint64
		lo, c1 = bits.Add64(lo, pLo, 0)
		hi, c2 = bits.Add64(hi, pHi, c1)
		if c2 != 0 {
			overflow = true
		}
	}
	addTerm(uncached, price.Input)
	addTerm(cached, price.Cached)
	addTerm(output, price.Output)
	const saturated = int64(1<<62 - 1)
	if overflow {
		return saturated
	}
	if hi == 0 && lo == 0 {
		return 0
	}
	var c1, c2 uint64
	lo, c1 = bits.Add64(lo, 500_000, 0)
	hi, c2 = bits.Add64(hi, 0, c1)
	if c2 != 0 || hi >= 1_000_000 {
		return saturated
	}
	q, _ := bits.Div64(hi, lo, 1_000_000)
	if q == 0 {
		return 1
	}
	if q > math.MaxInt64 {
		return saturated
	}
	return int64(q)
}

// KeyUsageCosts aggregates lifetime usage and equivalent USD cost per API key using the live model
// price catalog, working independently of whether any allocation scheme exists.
func (s *Service) KeyUsageCosts(ctx context.Context, userID int64, keyIDs []int64) (map[int64]KeyUsageSummary, error) {
	result := make(map[int64]KeyUsageSummary, len(keyIDs))
	if s == nil || userID <= 0 || len(keyIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, 0, len(keyIDs))
	args := make([]any, 0, len(keyIDs)+2)
	args = append(args, s.tenantID, userID)
	for _, id := range keyIDs {
		if id <= 0 {
			continue
		}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(placeholders) == 0 {
		return result, nil
	}
	query := fmt.Sprintf(`SELECT d.key_id, d.model,
		CAST(COALESCE(SUM(d.requests),0) AS INTEGER),
		CAST(COALESCE(SUM(d.input_tokens),0) AS INTEGER),
		CAST(COALESCE(SUM(d.output_tokens),0) AS INTEGER),
		CAST(COALESCE(SUM(d.cached_tokens),0) AS INTEGER)
		FROM usage_daily d
		JOIN account_groups g ON g.id = d.group_id
		WHERE g.tenant_id = ? AND d.user_id = ? AND d.key_id IN (%s)
		GROUP BY d.key_id, d.model`, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var keyID, reqs, inTok, outTok, cacheTok int64
		var model string
		if err := rows.Scan(&keyID, &model, &reqs, &inTok, &outTok, &cacheTok); err != nil {
			return nil, err
		}
		sum := result[keyID]
		sum.Requests += reqs
		sum.InputTokens += inTok
		sum.OutputTokens += outTok
		sum.CachedTokens += cacheTok
		if inTok > 0 || outTok > 0 || cacheTok > 0 {
			if s.pricing != nil {
				if price, ok := s.pricing.Lookup(model); ok {
					sum.EstimatedCostMicroUSD += estimateCostMicroUSD(price, inTok, outTok, cacheTok)
				} else {
					sum.HasUnpriced = true
				}
			} else {
				sum.HasUnpriced = true
			}
		}
		result[keyID] = sum
	}
	return result, rows.Err()
}

func recordAccountStatistics(ctx context.Context, exec db.DBTX, r db.RecordRequestParams) error {
	if exec == nil || r.UserID <= 0 || strings.TrimSpace(r.AccountID) == "" {
		return nil
	}
	model := r.Model
	if r.Provider != "" && model != "" {
		model = r.Provider + "/" + strings.TrimPrefix(model, r.Provider+"/")
	}
	var completed, incomplete, errCount, canceled, rejected int64
	switch r.Outcome {
	case "success":
		completed = 1
	case "incomplete":
		incomplete = 1
	case "error":
		errCount = 1
	case "canceled":
		canceled = 1
	case "rejected":
		rejected = 1
	}
	var inTok, outTok, cacheTok, inRep, outRep, cacheRep int64
	if r.InputTokens != nil {
		inTok = *r.InputTokens
		inRep = 1
	}
	if r.OutputTokens != nil {
		outTok = *r.OutputTokens
		outRep = 1
	}
	if r.CachedTokens != nil {
		cacheTok = *r.CachedTokens
		cacheRep = 1
	}
	hour := r.StartedAt - (r.StartedAt % 3600)
	_, err := exec.ExecContext(ctx, `INSERT INTO usage_account_hourly(
		tenant_id,hour,user_id,key_id,group_id,account_id,provider,model,
		requests,completed,incomplete,errors,canceled,rejected,duration_ms,
		input_tokens,output_tokens,cached_tokens,input_reported,output_reported,cached_reported
	) VALUES(
		(SELECT tenant_id FROM account_groups WHERE id=?),?,?,?,?,?,?,?,
		1,?,?,?,?,?,?,
		?,?,?,?,?,?
	) ON CONFLICT(tenant_id,hour,user_id,key_id,group_id,account_id,provider,model) DO UPDATE SET
		requests=usage_account_hourly.requests+excluded.requests,
		completed=usage_account_hourly.completed+excluded.completed,
		incomplete=usage_account_hourly.incomplete+excluded.incomplete,
		errors=usage_account_hourly.errors+excluded.errors,
		canceled=usage_account_hourly.canceled+excluded.canceled,
		rejected=usage_account_hourly.rejected+excluded.rejected,
		duration_ms=usage_account_hourly.duration_ms+excluded.duration_ms,
		input_tokens=usage_account_hourly.input_tokens+excluded.input_tokens,
		output_tokens=usage_account_hourly.output_tokens+excluded.output_tokens,
		cached_tokens=usage_account_hourly.cached_tokens+excluded.cached_tokens,
		input_reported=usage_account_hourly.input_reported+excluded.input_reported,
		output_reported=usage_account_hourly.output_reported+excluded.output_reported,
		cached_reported=usage_account_hourly.cached_reported+excluded.cached_reported`,
		r.GroupID, hour, r.UserID, r.KeyID, r.GroupID, r.AccountID, r.Provider, model,
		completed, incomplete, errCount, canceled, rejected, r.DurationMs,
		inTok, outTok, cacheTok, inRep, outRep, cacheRep,
	)
	return err
}

func pruneAccountUsage(ctx context.Context, connection *sql.DB, beforeHour int64) (int64, error) {
	res, err := connection.ExecContext(ctx, `DELETE FROM usage_account_hourly WHERE rowid IN (
		SELECT old.rowid FROM usage_account_hourly old WHERE old.hour < ? LIMIT ?
	)`, beforeHour, maintenanceBatchSize)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func windowStartForStamp(stamp int64, windows [][2]int64) (int64, bool) {
	// Windows are sorted and contiguous in ascending order.
	lo, hi := 0, len(windows)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if windows[mid][1] <= stamp {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(windows) && stamp >= windows[lo][0] && stamp < windows[lo][1] {
		return windows[lo][0], true
	}
	return 0, false
}

// enrichStatistics computes live-priced equivalent USD costs for Totals and every breakdown view,
// populates the per-Account breakdown, and returns per-Key equivalent USD costs inside the same
// snapshot transaction. Team reports (userID == 0) also receive a top-50 per-Key breakdown; personal
// reports populate page.Keys only when include_keys=1 is explicitly requested.
func (s *Service) enrichStatistics(
	ctx context.Context,
	tx *sql.Tx,
	page *Statistics,
	legacy bool,
	from int64,
	windows [][2]int64,
	userID, keyID int64,
) (map[string]int64, error) {
	page.Accounts = []Statistic{}

	// Load key display names (plus owner username for team usage) in this workspace.
	keyLabels := map[int64]string{}
	var keyRows *sql.Rows
	var err error
	if userID == 0 {
		keyRows, err = tx.QueryContext(ctx, `SELECT k.id, k.name, COALESCE(u.username, '')
			FROM api_keys k
			JOIN account_groups g ON g.id = k.group_id
			LEFT JOIN users u ON u.id = k.user_id
			WHERE g.tenant_id = ?`, s.tenantID)
	} else {
		keyRows, err = tx.QueryContext(ctx, `SELECT k.id, k.name, ''
			FROM api_keys k
			JOIN account_groups g ON g.id = k.group_id
			WHERE g.tenant_id = ? AND k.user_id = ?`, s.tenantID, userID)
	}
	if err != nil {
		return nil, err
	}
	for keyRows.Next() {
		var id int64
		var name, username string
		if err := keyRows.Scan(&id, &name, &username); err != nil {
			keyRows.Close()
			return nil, err
		}
		if userID == 0 && username != "" {
			keyLabels[id] = name + " (" + username + ")"
		} else {
			keyLabels[id] = name
		}
	}
	if err := keyRows.Close(); err != nil {
		return nil, err
	}
	if err := keyRows.Err(); err != nil {
		return nil, err
	}

	dayCost := make(map[string]int64, len(page.Days))
	modelCost := make(map[string]int64, len(page.Models))
	groupCost := make(map[string]int64, len(page.Groups))
	memberCost := make(map[string]int64, len(page.Members))
	keyCost := map[string]int64{}
	keyAgg := map[int64]*Statistic{}
	var totalCost int64

	var rows *sql.Rows
	if legacy {
		if userID == 0 {
			rows, err = tx.QueryContext(ctx, `SELECT s.day, s.user_id, s.group_id, s.key_id, s.model,
				CAST(COALESCE(SUM(s.requests),0) AS INTEGER),
				CAST(COALESCE(SUM(s.completed),0) AS INTEGER),
				CAST(COALESCE(SUM(s.incomplete),0) AS INTEGER),
				CAST(COALESCE(SUM(s.errors),0) AS INTEGER),
				CAST(COALESCE(SUM(s.canceled),0) AS INTEGER),
				CAST(COALESCE(SUM(s.rejected),0) AS INTEGER),
				CAST(COALESCE(SUM(s.duration_ms),0) AS INTEGER),
				CAST(COALESCE(SUM(s.input_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.output_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.cached_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.input_reported),0) AS INTEGER),
				CAST(COALESCE(SUM(s.output_reported),0) AS INTEGER),
				CAST(COALESCE(SUM(s.cached_reported),0) AS INTEGER)
				FROM usage_daily s JOIN account_groups g ON g.id = s.group_id
				WHERE g.tenant_id = ? AND s.day >= ? AND s.day < ?
				GROUP BY s.day, s.user_id, s.group_id, s.key_id, s.model`,
				s.tenantID, from, page.ToDay)
		} else {
			rows, err = tx.QueryContext(ctx, `SELECT s.day, s.user_id, s.group_id, s.key_id, s.model,
				CAST(COALESCE(SUM(s.requests),0) AS INTEGER),
				CAST(COALESCE(SUM(s.completed),0) AS INTEGER),
				CAST(COALESCE(SUM(s.incomplete),0) AS INTEGER),
				CAST(COALESCE(SUM(s.errors),0) AS INTEGER),
				CAST(COALESCE(SUM(s.canceled),0) AS INTEGER),
				CAST(COALESCE(SUM(s.rejected),0) AS INTEGER),
				CAST(COALESCE(SUM(s.duration_ms),0) AS INTEGER),
				CAST(COALESCE(SUM(s.input_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.output_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.cached_tokens),0) AS INTEGER),
				CAST(COALESCE(SUM(s.input_reported),0) AS INTEGER),
				CAST(COALESCE(SUM(s.output_reported),0) AS INTEGER),
				CAST(COALESCE(SUM(s.cached_reported),0) AS INTEGER)
				FROM usage_daily s JOIN account_groups g ON g.id = s.group_id
				WHERE g.tenant_id = ? AND s.day >= ? AND s.day < ? AND s.user_id = ? AND (s.key_id = ? OR ? = 0)
				GROUP BY s.day, s.user_id, s.group_id, s.key_id, s.model`,
				s.tenantID, from, page.ToDay, userID, keyID, keyID)
		}
	} else {
		if userID == 0 {
			rows, err = tx.QueryContext(ctx, `SELECT s.minute, s.user_id, s.group_id, s.key_id, s.model,
				s.requests, s.completed, s.incomplete, s.errors, s.canceled, s.rejected, s.duration_ms,
				s.input_tokens, s.output_tokens, s.cached_tokens, s.input_reported, s.output_reported, s.cached_reported
				FROM usage_minutes s
				WHERE s.tenant_id = ? AND s.minute >= ? AND s.minute < ?`,
				s.tenantID, from, page.ToDay)
		} else {
			rows, err = tx.QueryContext(ctx, `SELECT s.minute, s.user_id, s.group_id, s.key_id, s.model,
				s.requests, s.completed, s.incomplete, s.errors, s.canceled, s.rejected, s.duration_ms,
				s.input_tokens, s.output_tokens, s.cached_tokens, s.input_reported, s.output_reported, s.cached_reported
				FROM usage_minutes s
				WHERE s.tenant_id = ? AND s.minute >= ? AND s.minute < ? AND s.user_id = ? AND (s.key_id = ? OR ? = 0)`,
				s.tenantID, from, page.ToDay, userID, keyID, keyID)
		}
	}
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var stamp, uid, gid, kid int64
		var model string
		var m Metrics
		if err := rows.Scan(
			&stamp, &uid, &gid, &kid, &model,
			&m.Requests, &m.Completed, &m.Incomplete, &m.Errors, &m.Canceled, &m.Rejected, &m.DurationMs,
			&m.InputTokens, &m.OutputTokens, &m.CachedTokens, &m.InputReported, &m.OutputReported, &m.CachedReported,
		); err != nil {
			rows.Close()
			return nil, err
		}
		var cost int64
		if s.pricing != nil && (m.InputTokens > 0 || m.OutputTokens > 0 || m.CachedTokens > 0) {
			if price, ok := s.pricing.Lookup(model); ok {
				cost = estimateCostMicroUSD(price, m.InputTokens, m.OutputTokens, m.CachedTokens)
			}
		}
		totalCost += cost
		if dayStart, ok := windowStartForStamp(stamp, windows); ok {
			dayCost[strconv.FormatInt(dayStart, 10)] += cost
		}
		modelCost[model] += cost
		groupCost[strconv.FormatInt(gid, 10)] += cost
		memberCost[strconv.FormatInt(uid, 10)] += cost

		keyBucket := "0"
		if kid != 0 {
			if _, ok := keyLabels[kid]; ok {
				keyBucket = strconv.FormatInt(kid, 10)
			}
		}
		keyCost[keyBucket] += cost

		if userID == 0 {
			entry, ok := keyAgg[kid]
			if !ok {
				name := keyLabels[kid]
				if name == "" && kid != 0 {
					name = fmt.Sprintf("#%d", kid)
				}
				entry = &Statistic{ID: strconv.FormatInt(kid, 10), Name: name}
				keyAgg[kid] = entry
			}
			addMetrics(&entry.Metrics, m, cost)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	page.Totals.EstimatedCostMicroUSD = totalCost
	for i := range page.Days {
		page.Days[i].EstimatedCostMicroUSD = dayCost[page.Days[i].ID]
	}
	for i := range page.Models {
		page.Models[i].EstimatedCostMicroUSD = modelCost[page.Models[i].ID]
	}
	for i := range page.Groups {
		page.Groups[i].EstimatedCostMicroUSD = groupCost[page.Groups[i].ID]
	}
	for i := range page.Members {
		page.Members[i].EstimatedCostMicroUSD = memberCost[page.Members[i].ID]
	}

	if userID == 0 {
		keys := make([]Statistic, 0, len(keyAgg))
		for _, entry := range keyAgg {
			keys = append(keys, *entry)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].Requests != keys[j].Requests {
				return keys[i].Requests > keys[j].Requests
			}
			return keys[i].ID < keys[j].ID
		})
		if len(keys) > 50 {
			keys = keys[:50]
		}
		page.Keys = keys
	}

	// Populate per-account breakdown from usage_account_hourly.
	fromHour := from - (from % 3600)
	var accRows *sql.Rows
	if userID == 0 {
		accRows, err = tx.QueryContext(ctx, `SELECT s.account_id, COALESCE(a.name, ''), s.model,
			CAST(COALESCE(SUM(s.requests),0) AS INTEGER),
			CAST(COALESCE(SUM(s.completed),0) AS INTEGER),
			CAST(COALESCE(SUM(s.incomplete),0) AS INTEGER),
			CAST(COALESCE(SUM(s.errors),0) AS INTEGER),
			CAST(COALESCE(SUM(s.canceled),0) AS INTEGER),
			CAST(COALESCE(SUM(s.rejected),0) AS INTEGER),
			CAST(COALESCE(SUM(s.duration_ms),0) AS INTEGER),
			CAST(COALESCE(SUM(s.input_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.output_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.cached_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.input_reported),0) AS INTEGER),
			CAST(COALESCE(SUM(s.output_reported),0) AS INTEGER),
			CAST(COALESCE(SUM(s.cached_reported),0) AS INTEGER)
			FROM usage_account_hourly s
			LEFT JOIN accounts a ON a.id = s.account_id
			WHERE s.tenant_id = ? AND s.hour >= ? AND s.hour < ?
			GROUP BY s.account_id, COALESCE(a.name, ''), s.model`,
			s.tenantID, fromHour, page.ToDay)
	} else {
		accRows, err = tx.QueryContext(ctx, `SELECT s.account_id, COALESCE(a.name, ''), s.model,
			CAST(COALESCE(SUM(s.requests),0) AS INTEGER),
			CAST(COALESCE(SUM(s.completed),0) AS INTEGER),
			CAST(COALESCE(SUM(s.incomplete),0) AS INTEGER),
			CAST(COALESCE(SUM(s.errors),0) AS INTEGER),
			CAST(COALESCE(SUM(s.canceled),0) AS INTEGER),
			CAST(COALESCE(SUM(s.rejected),0) AS INTEGER),
			CAST(COALESCE(SUM(s.duration_ms),0) AS INTEGER),
			CAST(COALESCE(SUM(s.input_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.output_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.cached_tokens),0) AS INTEGER),
			CAST(COALESCE(SUM(s.input_reported),0) AS INTEGER),
			CAST(COALESCE(SUM(s.output_reported),0) AS INTEGER),
			CAST(COALESCE(SUM(s.cached_reported),0) AS INTEGER)
			FROM usage_account_hourly s
			LEFT JOIN accounts a ON a.id = s.account_id
			WHERE s.tenant_id = ? AND s.hour >= ? AND s.hour < ? AND s.user_id = ? AND (s.key_id = ? OR ? = 0)
			GROUP BY s.account_id, COALESCE(a.name, ''), s.model`,
			s.tenantID, fromHour, page.ToDay, userID, keyID, keyID)
	}
	if err != nil {
		return nil, err
	}
	accAgg := map[string]*Statistic{}
	for accRows.Next() {
		var accountID, accountName, model string
		var m Metrics
		if err := accRows.Scan(
			&accountID, &accountName, &model,
			&m.Requests, &m.Completed, &m.Incomplete, &m.Errors, &m.Canceled, &m.Rejected, &m.DurationMs,
			&m.InputTokens, &m.OutputTokens, &m.CachedTokens, &m.InputReported, &m.OutputReported, &m.CachedReported,
		); err != nil {
			accRows.Close()
			return nil, err
		}
		var cost int64
		if s.pricing != nil && (m.InputTokens > 0 || m.OutputTokens > 0 || m.CachedTokens > 0) {
			if price, ok := s.pricing.Lookup(model); ok {
				cost = estimateCostMicroUSD(price, m.InputTokens, m.OutputTokens, m.CachedTokens)
			}
		}
		entry, ok := accAgg[accountID]
		if !ok {
			name := accountName
			if name == "" {
				name = accountID
			}
			entry = &Statistic{ID: accountID, Name: name}
			accAgg[accountID] = entry
		}
		addMetrics(&entry.Metrics, m, cost)
	}
	if err := accRows.Close(); err != nil {
		return nil, err
	}
	if err := accRows.Err(); err != nil {
		return nil, err
	}

	accounts := make([]Statistic, 0, len(accAgg))
	for _, entry := range accAgg {
		accounts = append(accounts, *entry)
	}
	sort.Slice(accounts, func(i, j int) bool {
		if accounts[i].Requests != accounts[j].Requests {
			return accounts[i].Requests > accounts[j].Requests
		}
		return accounts[i].ID < accounts[j].ID
	})
	if len(accounts) > 50 {
		accounts = accounts[:50]
	}
	page.Accounts = accounts
	return keyCost, nil
}

func addMetrics(dst *Metrics, src Metrics, cost int64) {
	dst.Requests += src.Requests
	dst.Completed += src.Completed
	dst.Incomplete += src.Incomplete
	dst.Errors += src.Errors
	dst.Canceled += src.Canceled
	dst.Rejected += src.Rejected
	dst.DurationMs += src.DurationMs
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CachedTokens += src.CachedTokens
	dst.InputReported += src.InputReported
	dst.OutputReported += src.OutputReported
	dst.CachedReported += src.CachedReported
	dst.EstimatedCostMicroUSD += cost
}
