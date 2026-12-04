package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	log "github.com/sirupsen/logrus"
)

// UserBalanceRequest represents the JSON request for the user balance API
type UserBalanceRequest struct {
	TelegramID int64  `json:"telegram_id"`          // Telegram user ID
	AccountID  string `json:"account_id,omitempty"` // or the account ID instead
}

// PotBalance is one savings pot in the user balance response.
type PotBalance struct {
	Name    string `json:"name"`
	Balance int64  `json:"balance"` // sats
}

// UserBalanceResponse represents the JSON response for the user balance API.
//
// Savings pots are not separate wallets: their sats stay in the user's LNbits
// wallet and are only earmarked in the bot's DB. So Balance is the whole
// wallet (pots included), AvailableBalance is what the user can spend
// (wallet minus pots minus sats held by in-flight payments, never below 0; the
// same figure ReserveBalance checks a send against) and PotBalance is the sum
// of the pots.
type UserBalanceResponse struct {
	Success             bool         `json:"success"`
	TelegramID          int64        `json:"telegram_id"`
	AccountID           string       `json:"account_id,omitempty"`
	Balance             int64        `json:"balance"`               // Whole wallet in satoshis, pots included
	BalanceLKR          string       `json:"balance_lkr,omitempty"` // LKR conversion
	AvailableBalance    int64        `json:"available_balance"`     // Spendable sats (wallet minus pots and in-flight payments)
	AvailableBalanceLKR string       `json:"available_balance_lkr,omitempty"`
	PotBalance          int64        `json:"pot_balance"` // Sats locked in savings pots
	PotBalanceLKR       string       `json:"pot_balance_lkr,omitempty"`
	Pots                []PotBalance `json:"pots"` // Each pot, oldest first; [] when none
	FirstName           string       `json:"first_name,omitempty"`
	LastName            string       `json:"last_name,omitempty"`
	Username            string       `json:"username,omitempty"`
	CreatedAt           string       `json:"created_at,omitempty"`
	Message             string       `json:"message,omitempty"`
}

// UserBalance handles the /api/v1/userbalance endpoint for getting user balance by Telegram ID
func (s Service) UserBalance(w http.ResponseWriter, r *http.Request) {
	var req UserBalanceRequest
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		log.Errorf("[api/userbalance] Invalid JSON request: %v", err)
		RespondError(w, "Invalid JSON request")
		return
	}

	if req.AccountID != "" {
		id, msg := s.telegramIDForAccount(req.TelegramID, req.AccountID)
		if msg != "" {
			log.Warnf("[api/userbalance] Account %q: %s", req.AccountID, msg)
			writeBalanceFailure(w, req.TelegramID, msg)
			return
		}
		req.TelegramID = id
	}

	// Validate request
	if req.TelegramID <= 0 {
		RespondError(w, "Invalid Telegram ID")
		return
	}

	// Get user by Telegram ID
	user, err := telegram.GetUserByTelegramID(req.TelegramID, *s.Bot)
	if err != nil {
		log.Errorf("[api/userbalance] Failed to get user by Telegram ID %d: %v", req.TelegramID, err)
		writeBalanceFailure(w, req.TelegramID, "User not found or has no wallet")
		return
	}

	// Get user balance
	balance, err := s.Bot.GetUserBalance(user)
	if err != nil {
		log.Errorf("[api/userbalance] Failed to get balance for user %d: %v", req.TelegramID, err)
		writeBalanceFailure(w, req.TelegramID, "Failed to retrieve balance")
		return
	}

	// Pots are earmarked in the bot's DB; without them we can't say what is
	// spendable, so fail rather than report the whole wallet as available.
	pots, err := s.Bot.ListUserPots(user)
	if err != nil {
		log.Errorf("[api/userbalance] Failed to get pots for user %d: %v", req.TelegramID, err)
		writeBalanceFailure(w, req.TelegramID, "Failed to retrieve balance")
		return
	}
	// Sats held by this user's payments that lnbits hasn't accepted yet, so
	// available_balance is what ReserveBalance would let a send use now. The
	// wallet and the pots are separate reads, so a pot move in between can make
	// one answer off by that amount; fine for a display figure.
	reserved := telegram.ReservedBalance(req.TelegramID)
	available, potTotal, potList := balanceBreakdown(balance, pots, reserved)

	// Convert to LKR if possible
	balanceLKR := getLKRValue(balance)

	// Extract user details
	var firstName, lastName, username string
	if user.Telegram != nil {
		firstName = user.Telegram.FirstName
		lastName = user.Telegram.LastName
		username = user.Telegram.Username
	}

	response := UserBalanceResponse{
		Success:             true,
		TelegramID:          req.TelegramID,
		AccountID:           accountIDOf(user),
		Balance:             balance,
		BalanceLKR:          balanceLKR,
		AvailableBalance:    available,
		AvailableBalanceLKR: getLKRValue(available),
		PotBalance:          potTotal,
		PotBalanceLKR:       getLKRValue(potTotal),
		Pots:                potList,
		FirstName:           firstName,
		LastName:            lastName,
		Username:            username,
		CreatedAt:           user.CreatedAt.Format(time.RFC3339),
		Message:             "Balance retrieved successfully",
	}

	log.Infof("[api/userbalance] Balance retrieved for user %d: %d sats (available %d, pots %d)", req.TelegramID, balance, available, potTotal)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// balanceBreakdown splits a wallet balance into spendable sats and sats held
// in pots. Spendable is the wallet minus the pots minus reserved (sats held by
// in-flight payments), never below 0: what ReserveBalance checks a send
// against. The pot list is never nil, so it encodes as [].
func balanceBreakdown(walletBalance int64, pots []lnbits.SavingsPot, reserved int64) (available, potTotal int64, list []PotBalance) {
	list = make([]PotBalance, 0, len(pots))
	for _, p := range pots {
		potTotal += p.Balance
		list = append(list, PotBalance{Name: p.Name, Balance: p.Balance})
	}
	available = walletBalance - potTotal - reserved
	if available < 0 {
		available = 0
	}
	return available, potTotal, list
}

// balanceFailure is the answer when the balance can't be read. It has the
// same shape as a success (pots is [], not null), so a client that reads the
// fields before checking success still gets an empty list.
func balanceFailure(telegramID int64, message string) UserBalanceResponse {
	return UserBalanceResponse{
		Success:    false,
		TelegramID: telegramID,
		Pots:       []PotBalance{},
		Message:    message,
	}
}

func writeBalanceFailure(w http.ResponseWriter, telegramID int64, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(balanceFailure(telegramID, message))
}

// telegramIDForAccount is the Telegram ID of the wallet with accountID, for
// the DCA wallet calls that name a user in the body. A request names the user
// once: with telegram_id or with account_id. msg is the failure, or "".
func (s Service) telegramIDForAccount(telegramID int64, accountID string) (id int64, msg string) {
	if telegramID != 0 {
		return 0, "Send telegram_id or account_id, not both"
	}
	u, err := telegram.GetUserByAccountID(accountID, *s.Bot)
	if err != nil || u.Telegram == nil || u.Telegram.ID <= 0 {
		return 0, "User not found or has no wallet"
	}
	return u.Telegram.ID, ""
}
