package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	defaultUsersLimit = 50
	maxUsersLimit     = 100
	maxSearchLength   = 64
)

// userProfileColumns are the only users-table columns the analytics user
// endpoints read: never a wallet key.
const userProfileColumns = "id, telegram_id, telegram_first_name, telegram_last_name, telegram_username, " +
	"telegram_language_code, account_id, created_at, banned, wallet_id"

// userProfileRow is one users-table row as the analytics endpoints read it.
type userProfileRow struct {
	ID                   string // LNbits user ID: used for pots, never returned
	TelegramID           int64
	TelegramFirstName    string
	TelegramLastName     string
	TelegramUsername     string
	TelegramLanguageCode string
	AccountID            string
	CreatedAt            time.Time
	Banned               bool
	WalletID             string
}

// UserProfile is what the analytics API says about one user.
type UserProfile struct {
	TelegramID int64  `json:"telegram_id"` // 0 for an app wallet
	AccountID  string `json:"account_id"`
	Username   string `json:"username"`
	FirstName  string `json:"first_name"`
	LastName   string `json:"last_name"`
	Language   string `json:"language"`
	AppWallet  bool   `json:"app_wallet"`
	HasWallet  bool   `json:"has_wallet"`
	Banned     bool   `json:"banned"`
	CreatedAt  string `json:"created_at"`
}

func (r userProfileRow) profile() UserProfile {
	return UserProfile{
		TelegramID: r.TelegramID,
		AccountID:  r.AccountID,
		Username:   r.TelegramUsername,
		FirstName:  r.TelegramFirstName,
		LastName:   r.TelegramLastName,
		Language:   r.TelegramLanguageCode,
		AppWallet:  r.TelegramID <= 0,
		HasWallet:  r.WalletID != "",
		Banned:     r.Banned,
		CreatedAt:  r.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// UserListResponse answers GET /api/v1/analytics/users.
type UserListResponse struct {
	Status string        `json:"status"`
	Total  int64         `json:"total"` // users matching the filters
	Limit  int           `json:"limit"`
	Offset int           `json:"offset"`
	Users  []UserProfile `json:"users"`
}

// ListAnalyticsUsers lists users, newest first.
// Endpoint: GET /api/v1/analytics/users
// Query Parameters:
//   - search: a Telegram ID, an account ID, or text matched against the
//     username and first/last name (a leading @ is ignored)
//   - banned: "true" or "false" to filter on it
//   - limit (default 50, max 100), offset (max 100000)
func (s Service) ListAnalyticsUsers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := boundedInt(q.Get("limit"), defaultUsersLimit, 1, maxUsersLimit)
	offset := boundedInt(q.Get("offset"), 0, 0, maxAnalyticsOffset)

	db := s.Bot.DB.Users.Model(&lnbits.User{})
	if search := strings.TrimSpace(q.Get("search")); search != "" {
		if len(search) > maxSearchLength {
			RespondError(w, "search is too long")
			return
		}
		db = whereUserMatches(db, search)
	}
	switch q.Get("banned") {
	case "":
	case "true", "false":
		db = db.Where("banned = ?", q.Get("banned") == "true")
	default:
		RespondError(w, "banned must be true or false")
		return
	}

	resp := UserListResponse{Status: StatusOk, Limit: limit, Offset: offset, Users: []UserProfile{}}
	if err := db.Session(&gorm.Session{}).Count(&resp.Total).Error; err != nil {
		analyticsServerError(w, "users count", err)
		return
	}
	var rows []userProfileRow
	if err := db.Select(userProfileColumns).Order("created_at DESC").Limit(limit).Offset(offset).Scan(&rows).Error; err != nil {
		analyticsServerError(w, "users list", err)
		return
	}
	for _, row := range rows {
		resp.Users = append(resp.Users, row.profile())
	}
	writeAnalyticsJSON(w, resp)
}

// whereUserMatches filters on an exact ID, or on name text.
func whereUserMatches(db *gorm.DB, search string) *gorm.DB {
	if id, ok := telegram.ParseAccountID(search); ok {
		return db.Where("account_id = ?", id)
	}
	if n, err := strconv.ParseInt(search, 10, 64); err == nil && n > 0 {
		return db.Where("telegram_id = ?", n)
	}
	text := strings.TrimPrefix(search, "@")
	pattern := "%" + escapeLike(text) + "%"
	return db.Where("telegram_username LIKE ? ESCAPE '\\' OR telegram_first_name LIKE ? ESCAPE '\\' OR telegram_last_name LIKE ? ESCAPE '\\'",
		pattern, pattern, pattern)
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// UserDetailResponse answers GET /api/v1/analytics/users/{ref}.
type UserDetailResponse struct {
	Status    string              `json:"status"`
	User      UserProfile         `json:"user"`
	Balance   *UserBalanceSummary `json:"balance,omitempty"`
	Transfers UserTransferSummary `json:"internal_transfers"`
}

// UserBalanceSummary is the wallet balance read from LNbits.
type UserBalanceSummary struct {
	WalletSats int64  `json:"wallet_sats"` // whole wallet, pots included
	PotSats    int64  `json:"pot_sats"`
	Pots       int    `json:"pots"`
	Error      string `json:"error,omitempty"` // set when LNbits could not be read
}

// UserTransferSummary sums the user's successful in-bot transfers, all time.
type UserTransferSummary struct {
	SentCount      int64  `json:"sent_count"`
	SentSats       int64  `json:"sent_sats"`
	ReceivedCount  int64  `json:"received_count"`
	ReceivedSats   int64  `json:"received_sats"`
	FirstActivity  string `json:"first_activity,omitempty"`
	LatestActivity string `json:"latest_activity,omitempty"`
}

// GetAnalyticsUser returns one user's profile, balance and transfer totals.
// Endpoint: GET /api/v1/analytics/users/{ref}
//   - ref: Telegram ID or account ID
//   - with_balance: "false" skips the LNbits balance read
//
// The balance is read with the wallet's invoice (read-only) key, through
// LNbits' wallet info call; nothing is written, not even the cached balance.
func (s Service) GetAnalyticsUser(w http.ResponseWriter, r *http.Request) {
	row, err := findProfileRow(s.Bot.DB.Users, mux.Vars(r)["ref"])
	switch {
	case errors.Is(err, errBadUserRef):
		RespondError(w, "ref must be a Telegram ID or an account ID")
		return
	case errors.Is(err, gorm.ErrRecordNotFound):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(ErrorResponse{Message: "User not found"})
		return
	case err != nil:
		analyticsServerError(w, "user lookup", err)
		return
	}

	resp := UserDetailResponse{Status: StatusOk, User: row.profile()}
	if resp.Transfers, err = userTransferSummary(s.Bot.DB.Transactions, row); err != nil {
		analyticsServerError(w, "user transfers", err)
		return
	}
	if row.WalletID != "" && r.URL.Query().Get("with_balance") != "false" {
		resp.Balance = s.readOnlyBalance(r.Context(), row)
	}
	writeAnalyticsJSON(w, resp)
}

var errBadUserRef = errors.New("bad user ref")

// findProfileRow finds exactly one user by Telegram ID or account ID.
func findProfileRow(db *gorm.DB, ref string) (userProfileRow, error) {
	q := db.Model(&lnbits.User{}).Select(userProfileColumns)
	if id, ok := telegram.ParseAccountID(ref); ok {
		q = q.Where("account_id = ?", id)
	} else if n, err := strconv.ParseInt(strings.TrimSpace(ref), 10, 64); err == nil && n > 0 {
		q = q.Where("telegram_id = ?", n)
	} else {
		return userProfileRow{}, errBadUserRef
	}
	var rows []userProfileRow
	if err := q.Limit(2).Scan(&rows).Error; err != nil {
		return userProfileRow{}, err
	}
	switch len(rows) {
	case 0:
		return userProfileRow{}, gorm.ErrRecordNotFound
	case 1:
		return rows[0], nil
	default:
		return userProfileRow{}, errors.New("more than one user matches " + ref)
	}
}

// userTransferSummary matches the user the way RefKey does: by Telegram ID
// when there is one, otherwise by account ID.
func userTransferSummary(db *gorm.DB, row userProfileRow) (UserTransferSummary, error) {
	var sum UserTransferSummary
	fromCol, toCol, ref := "from_id", "to_id", interface{}(row.TelegramID)
	if row.TelegramID <= 0 {
		if row.AccountID == "" {
			return sum, nil
		}
		fromCol, toCol, ref = "from_account", "to_account", row.AccountID
	}
	type agg struct {
		N   int64
		Sum int64
	}
	for _, side := range []struct {
		col        string
		count, sat *int64
	}{{fromCol, &sum.SentCount, &sum.SentSats}, {toCol, &sum.ReceivedCount, &sum.ReceivedSats}} {
		var a agg
		if err := db.Model(&telegram.Transaction{}).Select("COUNT(*) AS n, COALESCE(SUM(amount), 0) AS sum").
			Where(side.col+" = ? AND success = ?", ref, true).Scan(&a).Error; err != nil {
			return sum, err
		}
		*side.count, *side.sat = a.N, a.Sum
	}
	for _, edge := range []struct {
		order string
		dst   *string
	}{{"time ASC", &sum.FirstActivity}, {"time DESC", &sum.LatestActivity}} {
		var t []struct{ Time time.Time }
		if err := db.Model(&telegram.Transaction{}).Select("time").
			Where("("+fromCol+" = ? OR "+toCol+" = ?) AND success = ?", ref, ref, true).
			Order(edge.order).Limit(1).Scan(&t).Error; err != nil {
			return sum, err
		}
		if len(t) == 1 {
			*edge.dst = t[0].Time.UTC().Format(time.RFC3339)
		}
	}
	return sum, nil
}

// readOnlyBalance reads the wallet balance with the invoice key and sums the
// user's pots. Unlike GetUserBalance it writes nothing back.
func (s Service) readOnlyBalance(ctx context.Context, row userProfileRow) *UserBalanceSummary {
	out := &UserBalanceSummary{}
	// Shares the analytics LNbits budget with the transaction exports
	if err := lnbits.RateLimiter.Wait(ctx); err != nil {
		out.Error = "LNbits balance unavailable"
		return out
	}
	var keys []struct {
		WalletID    string
		WalletInkey string
	}
	err := s.Bot.DB.Users.Model(&lnbits.User{}).Select("wallet_id, wallet_inkey").
		Where("id = ? AND wallet_id = ?", row.ID, row.WalletID).Limit(1).Scan(&keys).Error
	if err != nil || len(keys) != 1 || keys[0].WalletInkey == "" {
		out.Error = "wallet not readable"
		return out
	}
	info, err := s.Bot.Client.Info(lnbits.Wallet{ID: keys[0].WalletID, Inkey: keys[0].WalletInkey})
	if err != nil {
		log.Warnf("[Analytics] balance read failed for %s: %v", telegram.RefKey(row.TelegramID, row.AccountID), err)
		out.Error = "LNbits balance unavailable"
		return out
	}
	out.WalletSats = info.Balance / 1000
	pots, err := s.Bot.ListUserPots(&lnbits.User{ID: row.ID})
	if err != nil {
		out.Error = "pots unavailable"
		return out
	}
	out.Pots = len(pots)
	for _, p := range pots {
		out.PotSats += p.Balance
	}
	return out
}

func boundedInt(s string, def, min, max int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func writeAnalyticsJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(v)
}

func analyticsServerError(w http.ResponseWriter, what string, err error) {
	log.Errorf("[Analytics] %s: %v", what, err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	json.NewEncoder(w).Encode(ErrorResponse{Message: "Internal error"})
}
