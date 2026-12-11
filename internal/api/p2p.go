package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/netutil"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/LightningTipBot/LightningTipBot/internal/tgoidc"
	"github.com/LightningTipBot/LightningTipBot/internal/thirdparty"
	"github.com/LightningTipBot/LightningTipBot/internal/tma"
	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// InitDataHeader carries Telegram.WebApp.initData, unchanged, on P2P calls
// from the Mini App.
const InitDataHeader = "X-Telegram-Init-Data"

// IDTokenHeader carries the "Log In with Telegram" ID token, unchanged, on
// P2P calls from the web app. A request carries this or InitDataHeader.
const IDTokenHeader = "X-Telegram-ID-Token"

// p2pInvoiceWait is how long a pay-invoice request waits for settlement
// before answering "in_flight" and leaving the client to poll.
const p2pInvoiceWait = 15 * time.Second

type p2pCtxKey struct{}

func p2pSender(r *http.Request) *lnbits.User {
	u, _ := r.Context().Value(p2pCtxKey{}).(*lnbits.User)
	return u
}

// P2PErrorBody is the JSON error body. Code is stable; Message is for the user.
type P2PErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func p2pWriteJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func p2pFail(w http.ResponseWriter, status int, code, msg string) {
	p2pWriteJSON(w, status, P2PErrorBody{Code: code, Message: msg})
}

// p2pWriteErr maps errors from the telegram layer to HTTP responses.
func p2pWriteErr(w http.ResponseWriter, err error) {
	var pe *telegram.P2PError
	if !errors.As(err, &pe) {
		log.Errorf("[api/p2p] %v", err)
		p2pFail(w, http.StatusInternalServerError, "internal_error", "Something went wrong. Nothing was sent; try again.")
		return
	}
	status := http.StatusBadRequest
	switch pe.Code {
	case "wallet_unavailable":
		status = http.StatusServiceUnavailable
	case "invalid_account_id":
		status = http.StatusBadRequest
	case "sender_not_found", "sender_not_allowed":
		status = http.StatusForbidden
	case "recipient_not_found":
		status = http.StatusNotFound
	case "idempotency_conflict", "in_progress", "request_closed":
		status = http.StatusConflict
	case "not_found":
		status = http.StatusNotFound
	case "rate_limited":
		status = http.StatusTooManyRequests
	case "collector_not_allowed":
		status = http.StatusForbidden
	case "account_not_found":
		status = http.StatusNotFound
	case "account_has_telegram", "telegram_in_use", "telegram_wallet_busy":
		status = http.StatusConflict
	}
	p2pFail(w, status, pe.Code, pe.Message)
}

// rateLimiter allows n events per window per key.
type rateLimiter struct {
	mu     sync.Mutex
	n      int
	window time.Duration
	events map[string][]time.Time
}

func newRateLimiter(n int, window time.Duration) *rateLimiter {
	return &rateLimiter{n: n, window: window, events: map[string][]time.Time{}}
}

func (l *rateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	kept := l.events[key][:0]
	for _, t := range l.events[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.n {
		l.events[key] = kept
		return false
	}
	l.events[key] = append(kept, now)
	if len(l.events) > 10000 { // drop idle keys
		for k, ts := range l.events {
			if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
				delete(l.events, k)
			}
		}
	}
	return true
}

// P2PService serves /api/v1/p2p/*.
type P2PService struct {
	Bot      *telegram.TipBot
	payRate  *rateLimiter // send + invoice pay
	readRate *rateLimiter // resolve + decode
	pollRate *rateLimiter // transfer status
	// newWallets limits wallets created through /api/v1/init, for all users together.
	newWallets *rateLimiter
	// newAppWallets limits wallets created through POST /api/v1/wallet, for
	// all accounts together. Its own bucket, so a burst of app sign-ups can't
	// stop Telegram users from getting a wallet, and the reverse.
	newAppWallets *rateLimiter
	// creating serializes wallet creation per Telegram ID or account ID, so
	// repeated calls for one member wait for the first and find its wallet
	// instead of each taking a slot from the shared budget.
	creating *keyedLock
}

// p2pPollsPerMinute caps GET /transfers/{id} per sender: one poll every 2 s.
const p2pPollsPerMinute = 30

func NewP2PService(bot *telegram.TipBot) *P2PService {
	cfg := internal.Configuration.API.P2P
	return &P2PService{
		Bot:        bot,
		payRate:    newRateLimiter(cfg.RateLimitPerMinute, time.Minute),
		readRate:   newRateLimiter(cfg.RateLimitPerMinute*3, time.Minute),
		pollRate:   newRateLimiter(p2pPollsPerMinute, time.Minute),
		newWallets: newRateLimiter(p2pNewWalletsPerMinute, time.Minute),

		newAppWallets: newRateLimiter(p2pNewWalletsPerMinute, time.Minute),
		creating:      newKeyedLock(),
	}
}

// Auth is for every /api/v1/p2p/* endpoint. The DCA backend names the user
// with X-BDB-User, and its service signature covers that header. Any user
// with a bot wallet can be named. No Telegram credential is sent or checked
// here.
func (p *P2PService) Auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ref, ok := p.p2pVerifyService(w, r)
		if !ok {
			return
		}
		sender, err := p.Bot.P2PSenderRef(ref)
		if err != nil {
			p2pWriteErr(w, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), p2pCtxKey{}, sender)))
	}
}

type p2pTelegramCtxKey struct{}

// AuthNewUser is for POST /api/v1/init, the only call that carries a Telegram
// credential (init data or ID token). The bot checks it with Telegram, and
// the user does not need a wallet yet.
func (p *P2PService) AuthNewUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tg, ok := p.p2pVerifyLogin(w, r)
		if !ok {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), p2pTelegramCtxKey{}, tg)))
	}
}

// p2pVerifyService checks a call that names its user with X-BDB-User and
// returns that user as sent (a Telegram ID or an account ID).
func (p *P2PService) p2pVerifyService(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !p.p2pVerifyServiceSig(w, r) {
		return "", false
	}
	return p2pServiceUser(w, r)
}

// p2pVerifyServiceSig checks the caller's IP and the service signature. On
// failure it answers and returns false.
func (p *P2PService) p2pVerifyServiceSig(w http.ResponseWriter, r *http.Request) bool {
	cfg := internal.Configuration.API.P2P
	if len(cfg.AllowedNets) > 0 {
		ip := netutil.ClientIP(r, internal.Configuration.Bot.TrustedProxyNets)
		if !netutil.Contains(cfg.AllowedNets, ip) {
			log.Warnf("[api/p2p] Access denied for IP %v (not in api.p2p.allowed_networks)", ip)
			p2pFail(w, http.StatusForbidden, "forbidden", "Access denied.")
			return false
		}
	}
	if err := verifyP2PServiceSig(w, r, cfg.ServiceKey, time.Now()); err != nil {
		log.Warnf("[api/p2p] Rejected service signature from %s: %v", getClientIP(r), err)
		switch {
		case errors.Is(err, errP2PBodyTooLarge):
			p2pFail(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large.")
		case errors.Is(err, errP2PBodyRead):
			p2pFail(w, http.StatusBadRequest, "invalid_request", "Could not read the request.")
		default:
			p2pFail(w, http.StatusUnauthorized, "bad_service_signature", "Request could not be verified.")
		}
		return false
	}
	return true
}

// p2pVerifyLogin checks a /api/v1/init call: the service signature over the
// Telegram login, which the bot then checks with Telegram.
func (p *P2PService) p2pVerifyLogin(w http.ResponseWriter, r *http.Request) (*tb.User, bool) {
	if !p.p2pVerifyServiceSig(w, r) {
		return nil, false
	}
	if len(r.Header.Values(UserHeader)) > 0 {
		p2pFail(w, http.StatusUnauthorized, "login_required", "Log in needs the Telegram login, not X-BDB-User.")
		return nil, false
	}
	cfg := internal.Configuration.API.P2P
	return p2pIdentifyUser(w, r, cfg, time.Duration(cfg.InitDataMaxAge)*time.Second, time.Now())
}

// p2pServiceUser returns the user named in X-BDB-User, as sent: a numeric
// Telegram ID or an account ID. The service signature (checked first) covers
// the header, so only the DCA backend can name a user.
func p2pServiceUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Header.Get(InitDataHeader) != "" || r.Header.Get(IDTokenHeader) != "" {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "Send the Telegram login only to /api/v1/init; use X-BDB-User here.")
		return "", false
	}
	raw := r.Header.Get(UserHeader)
	if raw == "" {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "X-BDB-User is required.")
		return "", false
	}
	// One rule for every endpoint (CollectAuthMiddleware too): the header is
	// signed, so it must be the exact form we look up.
	if !validUserRef(raw) {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "X-BDB-User must be a numeric Telegram user ID or a lower-case account ID.")
		return "", false
	}
	if accountID, ok := telegram.ParseAccountID(raw); ok {
		return accountID, true
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "X-BDB-User must be a numeric Telegram user ID or an account ID.")
		return "", false
	}
	return strconv.FormatInt(id, 10), true
}

// p2pIdentify returns the Telegram user a request is for, from exactly one
// Telegram-signed credential: Mini App init data, or a "Log In with Telegram"
// ID token from the web app. The login must be no older than maxAge. On
// failure it answers 401 and returns false.
func p2pIdentify(w http.ResponseWriter, r *http.Request, cfg internal.APIP2PConfiguration, maxAge time.Duration, now time.Time) (int64, bool) {
	u, ok := p2pIdentifyUser(w, r, cfg, maxAge, now)
	if !ok {
		return 0, false
	}
	return u.ID, true
}

// p2pIdentifyUser is p2pIdentify, returning the user's Telegram profile from
// the credential.
func p2pIdentifyUser(w http.ResponseWriter, r *http.Request, cfg internal.APIP2PConfiguration, maxAge time.Duration, now time.Time) (*tb.User, bool) {
	initData, idToken := r.Header.Get(InitDataHeader), r.Header.Get(IDTokenHeader)
	switch {
	case initData != "" && idToken != "":
		log.Warnf("[api/p2p] Rejected request from %s with both init data and an ID token", getClientIP(r))
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "Send either Mini App init data or a Telegram login, not both.")
		return nil, false
	case idToken != "":
		if !cfg.OIDCEnabled {
			p2pFail(w, http.StatusUnauthorized, "unauthorized", "Telegram login is not enabled for this API.")
			return nil, false
		}
		u, err := tgoidc.Verify(idToken, tgoidc.Default, cfg.OIDCClientID, maxAge, now)
		if err != nil {
			log.Warnf("[api/p2p] Rejected ID token from %s: %v", getClientIP(r), err)
			p2pFail(w, http.StatusUnauthorized, "unauthorized", "Your Telegram login expired. Log in with Telegram again.")
			return nil, false
		}
		return &tb.User{ID: u.ID, Username: u.Username, FirstName: u.FirstName, LastName: u.LastName}, true
	default:
		u, err := tma.Verify(initData, internal.Configuration.Telegram.ApiKey, maxAge, now)
		if err != nil {
			log.Warnf("[api/p2p] Rejected init data from %s: %v", getClientIP(r), err)
			p2pFail(w, http.StatusUnauthorized, "unauthorized", "Your session expired. Close and reopen the Mini App.")
			return nil, false
		}
		return &tb.User{ID: u.ID, Username: u.Username, FirstName: u.FirstName, LastName: u.LastName, LanguageCode: u.LanguageCode, IsBot: u.IsBot}, true
	}
}

func (p *P2PService) limited(w http.ResponseWriter, l *rateLimiter, sender *lnbits.User) bool {
	if l.allow(telegram.UserKey(sender), time.Now()) {
		return false
	}
	p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a minute and try again.")
	return true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		p2pFail(w, http.StatusBadRequest, "invalid_json", "Invalid request body.")
		return false
	}
	return true
}

// RecipientResponse is what the Mini App shows on its review screen.
type RecipientResponse struct {
	TelegramID int64  `json:"telegram_id"`
	AccountID  string `json:"account_id,omitempty"`
	Username   string `json:"username,omitempty"`
	Name       string `json:"name"`
}

// recipient describes a bot user. accountID may be "" for a Telegram user
// stored before account IDs; it is then worked out from the Telegram ID.
func recipient(telegramID int64, accountID, username, name string) RecipientResponse {
	if accountID == "" && telegramID > 0 {
		accountID = telegram.TelegramAccountID(telegramID)
	}
	return RecipientResponse{TelegramID: telegramID, AccountID: accountID, Username: username, Name: name}
}

// recipientOf describes u.
func recipientOf(u *lnbits.User) RecipientResponse {
	return recipient(telegram.TelegramIDOf(u), telegram.AccountIDOf(u), telegram.TelegramUsernameOf(u), telegram.DisplayName(u.Telegram))
}

// Resolve: POST /api/v1/p2p/resolve {"to": "@name" | "123456" | account ID}
func (p *P2PService) Resolve(w http.ResponseWriter, r *http.Request) {
	sender := p2pSender(r)
	if p.limited(w, p.readRate, sender) {
		return
	}
	var req struct {
		To string `json:"to"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	u, err := p.Bot.P2PResolve(req.To)
	if err != nil {
		p2pWriteErr(w, err)
		return
	}
	if telegram.UserKey(u) == telegram.UserKey(sender) {
		p2pFail(w, http.StatusBadRequest, "self_send", "You can't send to yourself.")
		return
	}
	p2pWriteJSON(w, http.StatusOK, recipientOf(u))
}

// TransferResponse describes a transfer to the Mini App.
type TransferResponse struct {
	ID          string             `json:"id"`
	Kind        string             `json:"kind"`
	Status      string             `json:"status"`
	Amount      int64              `json:"amount"`
	AmountLKR   string             `json:"amount_lkr,omitempty"`
	Fee         int64              `json:"fee,omitempty"`
	Memo        string             `json:"memo,omitempty"`
	To          *RecipientResponse `json:"to,omitempty"`
	PaymentHash string             `json:"payment_hash,omitempty"`
	Description string             `json:"description,omitempty"`
	Preimage    string             `json:"preimage,omitempty"`
	Error       string             `json:"error,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
}

func toTransferResponse(t *telegram.P2PTransfer) TransferResponse {
	resp := TransferResponse{
		ID: t.ID, Kind: t.Kind, Status: t.Status, Amount: t.Amount, AmountLKR: thirdparty.FormatSatsWithLKR(t.Amount),
		Fee: t.Fee, Memo: t.Memo, PaymentHash: t.PaymentHash, Description: t.Description, Error: t.Error, CreatedAt: t.CreatedAt,
	}
	if t.Kind == telegram.P2PKindInternal {
		to := recipient(t.ToTelegramID, t.ToAccount(), t.ToUsername, t.ToName)
		resp.To = &to
		// The hash of the invoice the internal send paid: the same payment_hash
		// its row has in /api/v1/usertransactions, so a caller (the DCA backend
		// for a sale's collect) can find that row exactly.
		resp.PaymentHash = t.InternalPaymentHash
	}
	if t.Status == telegram.P2PCompleted {
		resp.Preimage = t.Preimage
	}
	return resp
}

// statusCode: 200 done (either way), 202 still running or settling.
// awaiting_confirmation only appears on transfers from before confirmations
// were removed.
func statusCode(t *telegram.P2PTransfer) int {
	switch t.Status {
	case telegram.P2PAwaitingConfirmation, telegram.P2PProcessing, telegram.P2PInFlight:
		return http.StatusAccepted
	}
	return http.StatusOK
}

// Send: POST /api/v1/p2p/send {"to_telegram_id" | "to_account_id", "amount", "memo", "idempotency_key"}
func (p *P2PService) Send(w http.ResponseWriter, r *http.Request) {
	sender := p2pSender(r)
	if p.limited(w, p.payRate, sender) {
		return
	}
	var req struct {
		ToTelegramID   int64  `json:"to_telegram_id"`
		ToAccountID    string `json:"to_account_id"`
		Amount         int64  `json:"amount"`
		Memo           string `json:"memo"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	toRef := strconv.FormatInt(req.ToTelegramID, 10)
	if req.ToAccountID != "" {
		if req.ToTelegramID != 0 {
			p2pFail(w, http.StatusBadRequest, "invalid_recipient", "Send to_telegram_id or to_account_id, not both.")
			return
		}
		accountID, ok := telegram.ParseAccountID(req.ToAccountID)
		if !ok {
			p2pFail(w, http.StatusBadRequest, "invalid_recipient", "to_account_id must be an account ID.")
			return
		}
		toRef = accountID
	} else if req.ToTelegramID <= 0 {
		p2pFail(w, http.StatusBadRequest, "invalid_recipient", "Send to_telegram_id or to_account_id.")
		return
	}
	t, _, err := p.Bot.P2PStartSend(sender, toRef, req.Amount, req.Memo, req.IdempotencyKey)
	if err != nil && t == nil {
		p2pWriteErr(w, err)
		return
	}
	if t, err = p.reload(t); err != nil {
		p2pWriteErr(w, err)
		return
	}
	p2pWriteJSON(w, statusCode(t), toTransferResponse(t))
}

// DecodeInvoice: POST /api/v1/p2p/invoice/decode {"invoice"}
func (p *P2PService) DecodeInvoice(w http.ResponseWriter, r *http.Request) {
	sender := p2pSender(r)
	if p.limited(w, p.readRate, sender) {
		return
	}
	var req struct {
		Invoice string `json:"invoice"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	dec, err := telegram.P2PDecodeInvoice(req.Invoice)
	if err != nil {
		p2pWriteErr(w, err)
		return
	}
	cfg := internal.Configuration.API.P2P
	p2pWriteJSON(w, http.StatusOK, map[string]interface{}{
		"amount": dec.Amount, "amount_lkr": thirdparty.FormatSatsWithLKR(dec.Amount),
		"description": dec.Description, "payment_hash": dec.PaymentHash, "expires_at": dec.ExpiresAt,
		"over_limit": dec.Amount > cfg.MaxAmount,
	})
}

// PayInvoice: POST /api/v1/p2p/invoice/pay {"invoice", "memo", "idempotency_key"}
func (p *P2PService) PayInvoice(w http.ResponseWriter, r *http.Request) {
	sender := p2pSender(r)
	if p.limited(w, p.payRate, sender) {
		return
	}
	var req struct {
		Invoice        string `json:"invoice"`
		Memo           string `json:"memo"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	t, _, err := p.Bot.P2PStartInvoice(sender, req.Invoice, req.Memo, req.IdempotencyKey)
	if err != nil && t == nil {
		p2pWriteErr(w, err)
		return
	}
	telegram.P2PWait(t.ID, p2pInvoiceWait)
	if t, err = p.reload(t); err != nil {
		p2pWriteErr(w, err)
		return
	}
	p2pWriteJSON(w, statusCode(t), toTransferResponse(t))
}

func (p *P2PService) reload(t *telegram.P2PTransfer) (*telegram.P2PTransfer, error) {
	fresh, err := p.Bot.P2PGet(t.ID)
	if err != nil {
		return nil, err
	}
	return fresh, nil
}

// Transfer: GET /api/v1/p2p/transfers/{id}. Only the sender can read it.
// lnbits is asked about a payment at most once per transfer every 20 s,
// however often this is polled.
func (p *P2PService) Transfer(w http.ResponseWriter, r *http.Request) {
	sender := p2pSender(r)
	if p.limited(w, p.pollRate, sender) {
		return
	}
	t, err := p.Bot.P2PGet(mux.Vars(r)["id"])
	if err != nil || t.FromKey() != telegram.UserKey(sender) {
		p2pFail(w, http.StatusNotFound, "not_found", "Transfer not found.")
		return
	}
	p.Bot.P2PRefresh(t)
	p2pWriteJSON(w, statusCode(t), toTransferResponse(t))
}

// Me: GET /api/v1/p2p/me. Balance and what is left of today's limit.
func (p *P2PService) Me(w http.ResponseWriter, r *http.Request) {
	body, err := p.meBody(p2pSender(r))
	if err != nil {
		p2pFail(w, http.StatusServiceUnavailable, "balance_unavailable", "Could not load your balance. Try again.")
		return
	}
	p2pWriteJSON(w, http.StatusOK, body)
}

func (p *P2PService) meBody(sender *lnbits.User) (map[string]interface{}, error) {
	balance, err := p.Bot.GetUserAvailableBalance(sender)
	if err != nil {
		return nil, err
	}
	used, _ := p.Bot.P2PDailyUsed(sender)
	cfg := internal.Configuration.API.P2P
	remaining := cfg.DailyLimit - used
	if remaining < 0 {
		remaining = 0
	}
	return map[string]interface{}{
		"telegram_id": telegram.TelegramIDOf(sender), "account_id": telegram.AccountIDOf(sender),
		"username": telegram.TelegramUsernameOf(sender), "name": telegram.DisplayName(sender.Telegram),
		"balance": balance, "balance_lkr": thirdparty.FormatSatsWithLKR(balance),
		"limits": map[string]int64{
			"max_amount": cfg.MaxAmount, "daily_limit": cfg.DailyLimit, "daily_used": used,
			"daily_remaining": remaining,
		},
	}, nil
}

// p2pNewWalletsPerMinute caps new wallets per minute across all users, once
// for /api/v1/init and once for POST /api/v1/wallet, so a leaked service key
// can't mass-create lnbits accounts.
const p2pNewWalletsPerMinute = 30

// Init: POST /api/v1/init {"referral_code"?}. Creates the user's wallet
// if they never pressed Start, then answers like /me with "created" and,
// for a new wallet, "can_message".
func (p *P2PService) Init(w http.ResponseWriter, r *http.Request) {
	tg, _ := r.Context().Value(p2pTelegramCtxKey{}).(*tb.User)
	if tg == nil {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "Request could not be verified.")
		return
	}
	if !p.readRate.allow("init:"+strconv.FormatInt(tg.ID, 10), time.Now()) {
		p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a minute and try again.")
		return
	}
	var req struct {
		ReferralCode string `json:"referral_code"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	unlock := p.creating.lock("tg:" + strconv.FormatInt(tg.ID, 10))
	defer unlock()
	if _, err := p.Bot.P2PSender(tg.ID); err != nil && !p.newWallets.allow("all", time.Now()) {
		p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many new wallets right now. Try again in a minute.")
		return
	}
	u, created, canMessage, err := p.Bot.P2PInit(tg, req.ReferralCode)
	if err != nil {
		p2pWriteErr(w, err)
		return
	}
	body, err := p.meBody(u)
	if err != nil {
		body = map[string]interface{}{"telegram_id": u.Telegram.ID, "account_id": telegram.AccountIDOf(u), "username": u.Telegram.Username, "name": telegram.DisplayName(u.Telegram)}
	}
	body["created"] = created
	status := http.StatusOK
	if created {
		body["can_message"] = canMessage
		status = http.StatusCreated
	}
	p2pWriteJSON(w, status, body)
}

// CreateWallet: POST /api/v1/wallet, with X-BDB-User set to an account ID.
// Creates the wallet of a member who signed in without Telegram, or returns
// the one the account already has. Answers like /me, with "created"; 201 for
// a new wallet. Only when api.p2p.app_wallets is on.
func (p *P2PService) CreateWallet(w http.ResponseWriter, r *http.Request) {
	ref, ok := p.p2pVerifyService(w, r)
	if !ok {
		return
	}
	accountID, ok := telegram.ParseAccountID(ref)
	if !ok {
		p2pFail(w, http.StatusBadRequest, "invalid_account_id", "X-BDB-User must be the account ID.")
		return
	}
	if !p.readRate.allow("wallet:"+accountID, time.Now()) {
		p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a minute and try again.")
		return
	}
	unlock := p.creating.lock("acct:" + accountID)
	defer unlock()
	if _, err := telegram.GetUserByAccountID(accountID, *p.Bot); err != nil && !p.newAppWallets.allow("all", time.Now()) {
		p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many new wallets right now. Try again in a minute.")
		return
	}
	u, created, err := p.Bot.CreateAppWallet(accountID)
	if err != nil {
		p2pWriteErr(w, err)
		return
	}
	if why := telegram.P2PEligible(u); why != "" {
		p2pFail(w, http.StatusForbidden, "sender_not_allowed", "This account "+why+".")
		return
	}
	body, err := p.meBody(u)
	if err != nil {
		body = map[string]interface{}{"telegram_id": telegram.TelegramIDOf(u), "account_id": telegram.AccountIDOf(u)}
	}
	body["created"] = created
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	p2pWriteJSON(w, status, body)
}

// JoinTelegram: POST /api/v1/wallet/telegram {"account_id": "<app wallet>"},
// signed like /api/v1/init (the Telegram credential names the user). Attaches
// that Telegram user to the app wallet; if they already have a Telegram
// wallet, its balance moves into the app wallet and it is retired (see
// telegram.JoinTelegramWallet). Safe to repeat. Only when
// api.p2p.app_wallets is on.
func (p *P2PService) JoinTelegram(w http.ResponseWriter, r *http.Request) {
	tg, _ := r.Context().Value(p2pTelegramCtxKey{}).(*tb.User)
	if tg == nil {
		p2pFail(w, http.StatusUnauthorized, "unauthorized", "Request could not be verified.")
		return
	}
	if !p.readRate.allow("join:"+strconv.FormatInt(tg.ID, 10), time.Now()) {
		p2pFail(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a minute and try again.")
		return
	}
	var req struct {
		AccountID string `json:"account_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	join, err := p.Bot.JoinTelegramWallet(tg, req.AccountID)
	if err != nil {
		p2pWriteErr(w, err)
		return
	}
	var retired interface{}
	if join.RetiredAccountID != "" {
		retired = join.RetiredAccountID
	}
	p2pWriteJSON(w, http.StatusOK, map[string]interface{}{
		"account_id":         telegram.AccountIDOf(join.Wallet),
		"telegram_id":        telegram.TelegramIDOf(join.Wallet),
		"moved_sats":         join.MovedSats,
		"retired_account_id": retired,
	})
}
