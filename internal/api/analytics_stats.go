package api

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	log "github.com/sirupsen/logrus"
)

const (
	// maxStatsDays caps the range of one stats request (and so its daily series).
	maxStatsDays = 400
	// defaultStatsDays is the range when no start_date is given.
	defaultStatsDays = 30
)

// StatsResponse is the answer of GET /api/v1/analytics/stats: totals only,
// never a single user's data.
type StatsResponse struct {
	Status    string        `json:"status"`
	Range     StatsRange    `json:"range"`
	Users     UserStats     `json:"users"`
	Transfers TransferStats `json:"internal_transfers"`
	Daily     []DailyStats  `json:"daily"`
	Scope     string        `json:"scope"`
}

// StatsRange is the half-open UTC interval [start, end) the stats cover.
type StatsRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Days  int    `json:"days"`
}

// UserStats counts wallets. All but new_in_range are all-time.
type UserStats struct {
	Total      int64 `json:"total"`
	WithWallet int64 `json:"with_wallet"`
	Telegram   int64 `json:"telegram"`
	AppWallets int64 `json:"app_wallets"`
	Banned     int64 `json:"banned"`
	NewInRange int64 `json:"new_in_range"`
}

// TransferStats sums the bot's internal transfers (tips, sends, faucets...)
// in the range. Volume counts successful transfers only.
type TransferStats struct {
	Count       int64       `json:"count"`
	Successful  int64       `json:"successful"`
	Failed      int64       `json:"failed"`
	VolumeSats  int64       `json:"volume_sats"`
	ActiveUsers int         `json:"active_users"`
	Senders     int         `json:"senders"`
	ByType      []TypeStats `json:"by_type"`
}

type TypeStats struct {
	Type       string `json:"type"`
	Count      int64  `json:"count"`
	Successful int64  `json:"successful"`
	VolumeSats int64  `json:"volume_sats"`
}

// DailyStats is one UTC day of the range.
type DailyStats struct {
	Date        string `json:"date"`
	NewUsers    int64  `json:"new_users"`
	Transfers   int64  `json:"transfers"`
	VolumeSats  int64  `json:"volume_sats"`
	ActiveUsers int    `json:"active_users"`
}

// statsTxRow is the part of a transaction row the stats read.
type statsTxRow struct {
	Time    time.Time
	FromId  int64
	ToId    int64
	Type    string
	Amount  int64
	Success bool
}

// userRef names a transfer party by Telegram ID; "" for none.
func userRef(telegramID int64) string {
	if telegramID <= 0 {
		return ""
	}
	return strconv.FormatInt(telegramID, 10)
}

// GetAnalyticsStats returns platform totals for a date range.
// Endpoint: GET /api/v1/analytics/stats
// Query Parameters:
//   - start_date: YYYY-MM-DD, RFC3339 or Unix timestamp (default: 30 days before end_date)
//   - end_date: same formats (default: now). A bare date includes that whole day.
//
// Only aggregates from the bot's own database: no LNbits calls, no wallet
// columns other than whether a wallet ID is set, and no per-user rows.
// Lightning payments in and out of the bot are not included (they live in
// LNbits, per wallet); /api/v1/analytics/transactions lists those.
func (s Service) GetAnalyticsStats(w http.ResponseWriter, r *http.Request) {
	start, end, errMsg := statsRange(r.URL.Query().Get("start_date"), r.URL.Query().Get("end_date"), time.Now())
	if errMsg != "" {
		RespondError(w, errMsg)
		return
	}
	resp, err := computeStats(s.Bot.DB, start, end)
	if err != nil {
		log.Errorf("[Analytics] stats: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Message: "Error computing stats"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

// statsRange turns the query's dates into a UTC [start, end) range, or says
// why it can't.
func statsRange(startStr, endStr string, now time.Time) (time.Time, time.Time, string) {
	end := now.UTC()
	if endStr != "" {
		t, err := parseDate(endStr)
		if err != nil {
			return time.Time{}, time.Time{}, "Invalid end_date format. Use YYYY-MM-DD, RFC3339 or Unix timestamp"
		}
		end = t.UTC()
		if isBareDate(endStr) {
			end = end.Add(24 * time.Hour) // the whole end day
		}
	}
	start := end.Add(-defaultStatsDays * 24 * time.Hour)
	if startStr != "" {
		t, err := parseDate(startStr)
		if err != nil {
			return time.Time{}, time.Time{}, "Invalid start_date format. Use YYYY-MM-DD, RFC3339 or Unix timestamp"
		}
		start = t.UTC()
	}
	if !start.Before(end) {
		return time.Time{}, time.Time{}, "start_date must be before end_date"
	}
	if end.Sub(start) > maxStatsDays*24*time.Hour {
		return time.Time{}, time.Time{}, "Range too long: at most 400 days"
	}
	return start, end, ""
}

func isBareDate(s string) bool {
	_, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	return err == nil
}

func computeStats(db *telegram.Databases, start, end time.Time) (*StatsResponse, error) {
	resp := &StatsResponse{
		Status: StatusOk,
		Scope:  "Users and in-bot transfers from the bot database. Lightning deposits/withdrawals (LNbits) are not included.",
	}

	// Stored times are in the bot's local zone; compare in the same zone.
	qStart, qEnd := start.In(time.Local), end.In(time.Local)

	days := map[string]*DailyStats{}
	dayActive := map[string]map[string]bool{}
	var order []string
	for d := start.Truncate(24 * time.Hour); d.Before(end); d = d.Add(24 * time.Hour) {
		key := d.Format("2006-01-02")
		days[key] = &DailyStats{Date: key}
		dayActive[key] = map[string]bool{}
		order = append(order, key)
	}
	resp.Range = StatsRange{Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339), Days: len(order)}

	counts := []struct {
		dst   *int64
		where string
		args  []interface{}
	}{
		{&resp.Users.Total, "", nil},
		{&resp.Users.WithWallet, "wallet_id IS NOT NULL AND wallet_id <> ''", nil},
		{&resp.Users.Telegram, "telegram_id > 0", nil},
		{&resp.Users.AppWallets, "telegram_id IS NULL OR telegram_id <= 0", nil},
		{&resp.Users.Banned, "banned = ?", []interface{}{true}},
	}
	for _, c := range counts {
		q := db.Users.Model(&lnbits.User{})
		if c.where != "" {
			q = q.Where(c.where, c.args...)
		}
		if err := q.Count(c.dst).Error; err != nil {
			return nil, err
		}
	}

	// New users per day
	rows, err := db.Users.Model(&lnbits.User{}).Select("created_at").
		Where("created_at >= ? AND created_at < ?", qStart, qEnd).Rows()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var created time.Time
		if err := rows.Scan(&created); err != nil {
			rows.Close()
			return nil, err
		}
		resp.Users.NewInRange++
		if d := days[created.UTC().Format("2006-01-02")]; d != nil {
			d.NewUsers++
		}
	}
	rows.Close()

	// Internal transfers
	txRows, err := db.Transactions.Model(&telegram.Transaction{}).
		Select("time, from_id, to_id, type, amount, success").
		Where("time >= ? AND time < ?", qStart, qEnd).Rows()
	if err != nil {
		return nil, err
	}
	defer txRows.Close()
	byType := map[string]*TypeStats{}
	active, senders := map[string]bool{}, map[string]bool{}
	for txRows.Next() {
		var tx statsTxRow
		if err := db.Transactions.ScanRows(txRows, &tx); err != nil {
			return nil, err
		}
		ts := byType[tx.Type]
		if ts == nil {
			ts = &TypeStats{Type: tx.Type}
			byType[tx.Type] = ts
		}
		ts.Count++
		resp.Transfers.Count++
		day := days[tx.Time.UTC().Format("2006-01-02")]
		if day != nil {
			day.Transfers++
		}
		if !tx.Success {
			resp.Transfers.Failed++
			continue
		}
		ts.Successful++
		ts.VolumeSats += tx.Amount
		resp.Transfers.Successful++
		resp.Transfers.VolumeSats += tx.Amount
		from := userRef(tx.FromId)
		to := userRef(tx.ToId)
		for _, k := range []string{from, to} {
			if k == "" {
				continue
			}
			active[k] = true
			if day != nil {
				dayActive[day.Date][k] = true
			}
		}
		if from != "" {
			senders[from] = true
		}
		if day != nil {
			day.VolumeSats += tx.Amount
		}
	}
	if err := txRows.Err(); err != nil {
		return nil, err
	}
	resp.Transfers.ActiveUsers = len(active)
	resp.Transfers.Senders = len(senders)
	resp.Transfers.ByType = make([]TypeStats, 0, len(byType))
	for _, ts := range byType {
		resp.Transfers.ByType = append(resp.Transfers.ByType, *ts)
	}
	sort.Slice(resp.Transfers.ByType, func(i, j int) bool {
		a, b := resp.Transfers.ByType[i], resp.Transfers.ByType[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Type < b.Type
	})

	resp.Daily = make([]DailyStats, 0, len(order))
	for _, key := range order {
		d := days[key]
		d.ActiveUsers = len(dayActive[key])
		resp.Daily = append(resp.Daily, *d)
	}
	return resp, nil
}
