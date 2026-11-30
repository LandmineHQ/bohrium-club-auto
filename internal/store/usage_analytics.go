package store

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// QueryGatewayAnalytics computes time-series, per-key, per-model, per-account, and key×model
// token consumption analytics over the requested window and filters.
func (s *Store) QueryGatewayAnalytics(opts UsageQueryOptions) (*GatewayAnalytics, error) {
	nowUTC := opts.Now
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	tzName := strings.TrimSpace(opts.Timezone)
	if tzName == "" {
		tzName = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
		tzName = "Asia/Shanghai"
	}
	nowLocal := nowUTC.In(loc)

	var (
		totalStored int64
		oldestSec   int64
	)
	_ = s.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(created_at), 0) FROM gateway_usage_logs`).Scan(&totalStored, &oldestSec)

	granularity := strings.ToLower(strings.TrimSpace(opts.Granularity))
	rangeDays := opts.RangeDays
	var fromLocal time.Time
	if rangeDays == 1 {
		if granularity != "day" {
			granularity = "hour"
		}
		fromLocal = nowLocal.Truncate(time.Hour).Add(-23 * time.Hour)
	} else if rangeDays > 1 {
		if granularity != "hour" {
			granularity = "day"
		}
		if granularity == "hour" && rangeDays > 14 {
			granularity = "day"
		}
		if granularity == "hour" {
			fromLocal = nowLocal.Truncate(time.Hour).Add(-time.Duration(rangeDays*24-1) * time.Hour)
		} else {
			y, m, d := nowLocal.Date()
			fromLocal = time.Date(y, m, d, 0, 0, 0, 0, loc).AddDate(0, 0, -(rangeDays - 1))
		}
	} else {
		rangeDays = 0
		if granularity != "hour" {
			granularity = "day"
		}
		if oldestSec > 0 {
			oldestLocal := time.Unix(oldestSec, 0).In(loc)
			y, m, d := oldestLocal.Date()
			fromLocal = time.Date(y, m, d, 0, 0, 0, 0, loc)
			if granularity == "hour" && nowLocal.Sub(fromLocal) > 14*24*time.Hour {
				granularity = "day"
			}
		} else {
			y, m, d := nowLocal.Date()
			fromLocal = time.Date(y, m, d, 0, 0, 0, 0, loc).AddDate(0, 0, -6)
		}
	}

	out := &GatewayAnalytics{
		RangeDays:          rangeDays,
		Granularity:        granularity,
		Timezone:           tzName,
		From:               fromLocal.UTC(),
		To:                 nowUTC,
		TimeSeries:         make([]TimeSeriesBucket, 0),
		ByKey:              make([]DimensionUsage, 0),
		ByModel:            make([]DimensionUsage, 0),
		ByAccount:          make([]DimensionUsage, 0),
		ByKeyModel:         make([]KeyModelUsage, 0),
		AvailableKeys:      s.distinctUsageOptions(`api_key_id`, `api_key_name`),
		AvailableModels:    s.distinctUsageOptions(`model`, `model`),
		AvailableAccounts:  s.distinctUsageOptions(`account_id`, `account_label`),
		TotalStoredRecords: totalStored,
	}
	if oldestSec > 0 {
		t := time.Unix(oldestSec, 0).UTC()
		out.OldestRecordAt = &t
	}

	bucketIdx := make(map[string]int)
	if granularity == "hour" {
		cur := fromLocal.Truncate(time.Hour)
		end := nowLocal.Truncate(time.Hour)
		for !cur.After(end) {
			key := cur.Format("2006-01-02 15:00")
			label := cur.Format("01-02 15:00")
			if rangeDays == 1 {
				label = cur.Format("15:00")
			}
			bucketIdx[key] = len(out.TimeSeries)
			out.TimeSeries = append(out.TimeSeries, TimeSeriesBucket{
				Bucket: key,
				Label:  label,
			})
			cur = cur.Add(time.Hour)
		}
	} else {
		y, m, d := fromLocal.Date()
		cur := time.Date(y, m, d, 0, 0, 0, 0, loc)
		ey, em, ed := nowLocal.Date()
		end := time.Date(ey, em, ed, 0, 0, 0, 0, loc)
		for !cur.After(end) {
			key := cur.Format("2006-01-02")
			label := cur.Format("01-02")
			bucketIdx[key] = len(out.TimeSeries)
			out.TimeSeries = append(out.TimeSeries, TimeSeriesBucket{
				Bucket: key,
				Label:  label,
			})
			cur = cur.AddDate(0, 0, 1)
		}
	}

	var (
		clauses []string
		args    []any
	)
	if rangeDays > 0 {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, fromLocal.UTC().Unix())
	}
	if k := strings.TrimSpace(opts.APIKeyID); k != "" {
		clauses = append(clauses, "api_key_id = ?")
		args = append(args, k)
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, m)
	}
	if a := strings.TrimSpace(opts.AccountID); a != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, a)
	}

	query := `
		SELECT created_at, api_key_id, api_key_name, account_id, account_label,
		       model, status, first_token_ms, duration_ms, prompt_tokens, completion_tokens,
		       reasoning_tokens, cached_tokens, total_tokens, usage_multiplier, weighted_tokens, error,
		       COALESCE(photon_cost, 0), COALESCE(photon_state, '')
		FROM gateway_usage_logs
	`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at ASC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type dimAcc struct {
		DimensionUsage
		durationSum int64
	}
	keyMap := make(map[string]*dimAcc)
	modelMap := make(map[string]*dimAcc)
	accMap := make(map[string]*dimAcc)
	kmMap := make(map[string]*KeyModelUsage)

	var (
		totalDuration int64
		totalTTFT     int64
		ttftCount     int64
	)

	for rows.Next() {
		var (
			tsSec                                             int64
			keyID, keyName, accID, accLabel, model            string
			status                                            int
			ttftMs, durMs, pTok, cTok, rTok, cacheTok, totTok int64
			usageMult, wTok, photonCost                       float64
			errStr, photonState                               string
		)
		if err := rows.Scan(
			&tsSec, &keyID, &keyName, &accID, &accLabel,
			&model, &status, &ttftMs, &durMs, &pTok, &cTok,
			&rTok, &cacheTok, &totTok, &usageMult, &wTok, &errStr,
			&photonCost, &photonState,
		); err != nil {
			continue
		}
		if totTok == 0 && (pTok > 0 || cTok > 0) {
			totTok = pTok + cTok
		}
		if wTok == 0 && totTok > 0 {
			m := usageMult
			if m <= 0 {
				m = 1
			}
			wTok = float64(totTok) * m
		}
		okCall := status >= 200 && status < 300 && errStr == ""

		out.Summary.TotalRequests++
		if okCall {
			out.Summary.SuccessRequests++
		} else {
			out.Summary.FailedRequests++
		}
		out.Summary.PromptTokens += pTok
		out.Summary.CompletionTokens += cTok
		out.Summary.ReasoningTokens += rTok
		out.Summary.CachedTokens += cacheTok
		out.Summary.TotalTokens += totTok
		out.Summary.WeightedTokens += wTok
		if photonState == PhotonStateSettled {
			out.Summary.PhotonSettled += photonCost
		} else if photonState == PhotonStatePriced {
			out.Summary.PhotonPriced += photonCost
		}
		totalDuration += durMs
		if ttftMs > 0 {
			totalTTFT += ttftMs
			ttftCount++
		}

		tLocal := time.Unix(tsSec, 0).In(loc)
		bKey := tLocal.Format("2006-01-02")
		if granularity == "hour" {
			bKey = tLocal.Format("2006-01-02 15:00")
		}
		if idx, exists := bucketIdx[bKey]; exists {
			b := &out.TimeSeries[idx]
			b.Requests++
			if okCall {
				b.SuccessRequests++
			} else {
				b.FailedRequests++
			}
			b.PromptTokens += pTok
			b.CompletionTokens += cTok
			b.ReasoningTokens += rTok
			b.CachedTokens += cacheTok
			b.TotalTokens += totTok
			b.WeightedTokens = round1(b.WeightedTokens + wTok)
			if photonState == PhotonStateSettled {
				b.PhotonSettled += photonCost
			} else if photonState == PhotonStatePriced {
				b.PhotonPriced += photonCost
			}
		}

		if keyID == "" {
			keyID = "default"
		}
		if keyName == "" {
			keyName = keyID
		}
		kd, exists := keyMap[keyID]
		if !exists {
			kd = &dimAcc{DimensionUsage: DimensionUsage{ID: keyID, Name: keyName}}
			keyMap[keyID] = kd
		} else if keyName != "" && keyName != keyID {
			kd.Name = keyName
		}
		kd.Requests++
		if okCall {
			kd.SuccessRequests++
		} else {
			kd.FailedRequests++
		}
		kd.PromptTokens += pTok
		kd.CompletionTokens += cTok
		kd.ReasoningTokens += rTok
		kd.CachedTokens += cacheTok
		kd.TotalTokens += totTok
		kd.WeightedTokens = round1(kd.WeightedTokens + wTok)
		if photonState == PhotonStateSettled {
			kd.PhotonSettled += photonCost
		} else if photonState == PhotonStatePriced {
			kd.PhotonPriced += photonCost
		}
		kd.durationSum += durMs

		mID := strings.TrimSpace(model)
		if mID == "" {
			mID = "(unknown)"
		}
		md, exists := modelMap[mID]
		if !exists {
			md = &dimAcc{DimensionUsage: DimensionUsage{ID: mID, Name: mID}}
			modelMap[mID] = md
		}
		md.Requests++
		if okCall {
			md.SuccessRequests++
		} else {
			md.FailedRequests++
		}
		md.PromptTokens += pTok
		md.CompletionTokens += cTok
		md.ReasoningTokens += rTok
		md.CachedTokens += cacheTok
		md.TotalTokens += totTok
		md.WeightedTokens = round1(md.WeightedTokens + wTok)
		if photonState == PhotonStateSettled {
			md.PhotonSettled += photonCost
		} else if photonState == PhotonStatePriced {
			md.PhotonPriced += photonCost
		}
		md.durationSum += durMs

		aID := strings.TrimSpace(accID)
		aName := strings.TrimSpace(accLabel)
		if aID == "" {
			aID = "_unrouted"
			aName = "未路由/失败"
		} else if aName == "" {
			aName = aID
		}
		ad, exists := accMap[aID]
		if !exists {
			ad = &dimAcc{DimensionUsage: DimensionUsage{ID: aID, Name: aName}}
			accMap[aID] = ad
		} else if aName != "" && aName != aID {
			ad.Name = aName
		}
		ad.Requests++
		if okCall {
			ad.SuccessRequests++
		} else {
			ad.FailedRequests++
		}
		ad.PromptTokens += pTok
		ad.CompletionTokens += cTok
		ad.ReasoningTokens += rTok
		ad.CachedTokens += cacheTok
		ad.TotalTokens += totTok
		ad.WeightedTokens = round1(ad.WeightedTokens + wTok)
		if photonState == PhotonStateSettled {
			ad.PhotonSettled += photonCost
		} else if photonState == PhotonStatePriced {
			ad.PhotonPriced += photonCost
		}
		ad.durationSum += durMs

		kmKey := keyID + "\x00" + mID
		km, exists := kmMap[kmKey]
		if !exists {
			km = &KeyModelUsage{APIKeyID: keyID, APIKeyName: keyName, Model: mID}
			kmMap[kmKey] = km
		}
		km.Requests++
		km.PromptTokens += pTok
		km.CompletionTokens += cTok
		km.ReasoningTokens += rTok
		km.CachedTokens += cacheTok
		km.TotalTokens += totTok
		km.WeightedTokens = round1(km.WeightedTokens + wTok)
	}

	out.Summary.WeightedTokens = round1(out.Summary.WeightedTokens)
	if out.Summary.TotalRequests > 0 {
		out.Summary.SuccessRate = round1(float64(out.Summary.SuccessRequests) * 100 / float64(out.Summary.TotalRequests))
		out.Summary.AvgDurationMs = round1(float64(totalDuration) / float64(out.Summary.TotalRequests))
	}
	if ttftCount > 0 {
		out.Summary.AvgFirstTokenMs = round1(float64(totalTTFT) / float64(ttftCount))
	}
	out.Summary.ActiveKeys = len(keyMap)
	out.Summary.ActiveModels = len(modelMap)
	out.Summary.ActiveAccounts = len(accMap)

	finalizeDims := func(m map[string]*dimAcc) []DimensionUsage {
		list := make([]DimensionUsage, 0, len(m))
		for _, item := range m {
			d := item.DimensionUsage
			if d.Requests > 0 {
				d.AvgDurationMs = round1(float64(item.durationSum) / float64(d.Requests))
			}
			if out.Summary.TotalTokens > 0 {
				d.SharePercent = round1(float64(d.TotalTokens) * 100 / float64(out.Summary.TotalTokens))
			} else if out.Summary.TotalRequests > 0 {
				d.SharePercent = round1(float64(d.Requests) * 100 / float64(out.Summary.TotalRequests))
			}
			list = append(list, d)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].TotalTokens != list[j].TotalTokens {
				return list[i].TotalTokens > list[j].TotalTokens
			}
			if list[i].Requests != list[j].Requests {
				return list[i].Requests > list[j].Requests
			}
			return list[i].ID < list[j].ID
		})
		return list
	}

	out.ByKey = finalizeDims(keyMap)
	out.ByModel = finalizeDims(modelMap)
	out.ByAccount = finalizeDims(accMap)

	for _, km := range kmMap {
		out.ByKeyModel = append(out.ByKeyModel, *km)
	}
	sort.Slice(out.ByKeyModel, func(i, j int) bool {
		if out.ByKeyModel[i].TotalTokens != out.ByKeyModel[j].TotalTokens {
			return out.ByKeyModel[i].TotalTokens > out.ByKeyModel[j].TotalTokens
		}
		return out.ByKeyModel[i].Requests > out.ByKeyModel[j].Requests
	})
	if len(out.ByKeyModel) > 50 {
		out.ByKeyModel = out.ByKeyModel[:50]
	}

	return out, rows.Err()
}

func (s *Store) distinctUsageOptions(idCol, nameCol string) []FilterOption {
	q := fmt.Sprintf(`
		SELECT %s, MAX(%s)
		FROM gateway_usage_logs
		WHERE %s != ''
		GROUP BY %s
		ORDER BY MAX(created_at) DESC
		LIMIT 100
	`, idCol, nameCol, idCol, idCol)
	rows, err := s.db.Query(q)
	if err != nil {
		return []FilterOption{}
	}
	defer rows.Close()
	out := make([]FilterOption, 0)
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil && id != "" {
			if name == "" {
				name = id
			}
			out = append(out, FilterOption{ID: id, Name: name})
		}
	}
	return out
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
