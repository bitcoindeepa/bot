package lnbits

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/satdress"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"

	"github.com/imroc/req"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/gorm"
)

type Client struct {
	header req.Header
	// adminHeader carries the ACL bearer token for /users/api/v1. It is kept
	// separate from header so wallet calls cannot present it, and so the token
	// cannot be used to spend: it is scoped to account management only.
	adminHeader req.Header
	url         string
	// health tracks LNbits reachability; http and payHTTP report into it.
	health     *Health
	http       *req.Req
	payHTTP    *req.Req
	AdminKey   string
	InvoiceKey string
}

type User struct {
	ID           string       `json:"id"`
	Name         string       `json:"name" gorm:"primaryKey"`
	Initialized  bool         `json:"initialized"`
	Telegram     *tb.User     `gorm:"embedded;embeddedPrefix:telegram_"`
	Wallet       *Wallet      `gorm:"embedded;embeddedPrefix:wallet_"`
	StateKey     UserStateKey `json:"stateKey"`
	StateData    string       `json:"stateData"`
	CreatedAt    time.Time    `json:"created"`
	UpdatedAt    time.Time    `json:"updated"`
	AnonID       string       `json:"anon_id"`
	AnonIDSha256 string       `json:"anon_id_sha256"`
	UUID         string       `json:"uuid"`
	AccountID    string       `json:"account_id"` // shared with the DCA backend; see telegram.TelegramAccountID
	Banned       bool         `json:"banned"`
	Settings     *Settings    `json:"settings" gorm:"foreignKey:id"`

	// LimitsKey keys the wallet's limits, idempotency, reservations and rate
	// counters. Set once (BeforeSave) and never recomputed, so it doesn't
	// change when Telegram is attached to an app wallet. Not state_key: that
	// column is the chat state.
	LimitsKey string `json:"limits_key" gorm:"index"`

	// RetiredAt is set when this Telegram wallet was joined into an app
	// wallet (telegram.JoinTelegramWallet). A retired wallet is kept for the
	// record only: its Telegram ID and username are cleared, so no lookup by
	// Telegram finds it, it can't send or receive, and no save can bring it
	// back (BeforeSave).
	RetiredAt *time.Time `json:"retired_at,omitempty"`
	// RetiredInto is the account ID of the wallet it was joined into.
	RetiredInto string `json:"retired_into,omitempty"`
	// RetiredTelegramID is the Telegram ID it had.
	RetiredTelegramID int64 `json:"retired_telegram_id,omitempty"`
}

// Retired reports whether u is a retired wallet (see RetiredAt).
func (u *User) Retired() bool { return u != nil && u.RetiredAt != nil }

type Settings struct {
	ID      string          `json:"id" gorm:"primarykey"`
	Display DisplaySettings `gorm:"embedded;embeddedPrefix:display_"`
	Node    NodeSettings    `gorm:"embedded;embeddedPrefix:node_"`
	Nostr   NostrSettings   `gorm:"embedded;embeddedPrefix:nostr_"`
}

type DisplaySettings struct {
	DisplayCurrency string `json:"displaycurrency"`
}
type NostrSettings struct {
	PubKey string `json:"pubkey"`
}
type NodeSettings struct {
	NodeType     string                 `json:"nodetype"`
	LNDParams    *satdress.LNDParams    `gorm:"embedded;embeddedPrefix:lndparams_"`
	LNbitsParams *satdress.LNBitsParams `gorm:"embedded;embeddedPrefix:lnbitsparams_"`
}

const (
	UserStateConfirmPayment = iota + 1
	UserStateConfirmSend
	UserStateLNURLEnterAmount
	UserStateConfirmLNURLPay
	UserEnterAmount
	UserHasEnteredAmount
	UserEnterUser
	UserHasEnteredUser
	UserEnterShopTitle
	UserStateShopItemSendPhoto
	UserStateShopItemSendTitle
	UserStateShopItemSendDescription
	UserStateShopItemSendPrice
	UserStateShopItemSendItemFile
	UserEnterShopsDescription
	UserEnterDallePrompt
)

type UserStateKey int

func (u *User) ResetState() {
	u.StateData = ""
	u.StateKey = 0
}

type InvoiceParams struct {
	Out                 bool   `json:"out"`                            // must be True if invoice is payed, False if invoice is received
	Amount              int64  `json:"amount"`                         // amount in Satoshi
	Memo                string `json:"memo,omitempty"`                 // the invoice memo.
	Webhook             string `json:"webhook,omitempty"`              // the webhook to fire back to when payment is received.
	DescriptionHash     string `json:"description_hash,omitempty"`     // the invoice description hash.
	UnhashedDescription string `json:"unhashed_description,omitempty"` // the unhashed invoice description.
}

type PaymentParams struct {
	Out    bool   `json:"out"`
	Bolt11 string `json:"bolt11"`
}
type PayParams struct {
	// the BOLT11 payment request you want to pay.
	PaymentRequest string `json:"payment_request"`

	// custom data you may want to associate with this invoice. optional.
	PassThru map[string]interface{} `json:"passThru"`
}

type TransferParams struct {
	Memo         string `json:"memo"`           // the transfer description.
	NumSatoshis  int64  `json:"num_satoshis"`   // the transfer amount.
	DestWalletId string `json:"dest_wallet_id"` // the key or id of the destination
}

type Error struct {
	Detail     string `json:"detail"`
	Message    string `json:"message"`
	StatusCode int    `json:"-"`
	RawBody    string `json:"-"`
}

func (err Error) Error() string {
	if err.Detail != "" {
		return err.Detail
	}
	if err.Message != "" {
		return err.Message
	}
	if err.RawBody != "" {
		return fmt.Sprintf("LNbits HTTP %d: %s", err.StatusCode, err.RawBody)
	}
	if err.StatusCode != 0 {
		return fmt.Sprintf("LNbits HTTP %d: unknown error", err.StatusCode)
	}
	return "unknown LNbits error"
}

type Wallet struct {
	ID       string `json:"id" gorm:"id"`
	Adminkey string `json:"adminkey"`
	Inkey    string `json:"inkey"`
	Balance  int64  `json:"balance"`
	Name     string `json:"name"`
	User     string `json:"user"`
}

// UnixTime is a payment timestamp in unix seconds. lnbits 0.x serialises
// `time` as a number, 1.x as an RFC3339 string, so decoding accepts either and
// normalises to seconds. Encoding always emits the number, keeping the API
// responses this type is serialised into unchanged.
type UnixTime int64

func (t *UnixTime) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "null" || s == `""` {
		return nil
	}
	if b[0] != '"' {
		var n int64
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*t = UnixTime(n)
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339, str)
	if err != nil {
		return fmt.Errorf("lnbits: unrecognised payment time %q: %w", str, err)
	}
	*t = UnixTime(parsed.Unix())
	return nil
}

type Payment struct {
	CheckingID string `json:"checking_id"`
	Pending    bool   `json:"pending"`
	// Status is reported by lnbits 0.12 and newer ("success"/"pending"/"failed")
	// and is absent on older versions, which describe a payment with Pending.
	// omitempty keeps it out of the payloads this type is serialised into, so
	// adding it does not change any existing API response.
	Status        string      `json:"status,omitempty"`
	Amount        int64       `json:"amount"`
	Fee           int64       `json:"fee"`
	Memo          string      `json:"memo"`
	Time          UnixTime    `json:"time"`
	Bolt11        string      `json:"bolt11"`
	Preimage      string      `json:"preimage"`
	PaymentHash   string      `json:"payment_hash"`
	Extra         struct{}    `json:"extra"`
	WalletID      string      `json:"wallet_id"`
	Webhook       interface{} `json:"webhook"`
	WebhookStatus interface{} `json:"webhook_status"`
}

type LNbitsPayment struct {
	Paid     bool   `json:"paid"`
	Preimage string `json:"preimage"`
	// Status and Fee are populated by lnbits versions that return the payment
	// itself rather than wrapping it in Details. omitempty keeps them out of
	// the payloads this type is serialised into (/api/v1/paymentstatus and
	// /api/v1/invoicestatus), so adding them changes no existing response.
	Status  string  `json:"status,omitempty"`
	Fee     int64   `json:"fee,omitempty"`
	Details Payment `json:"details,omitempty"`
}

type Payments []Payment

type Invoice struct {
	PaymentHash    string `json:"payment_hash"`
	PaymentRequest string `json:"payment_request"`
}

// ErrWalletRetired: a save would overwrite a retired wallet.
var ErrWalletRetired = errors.New("lnbits: the wallet is retired")

// ErrTelegramChanged: a save would give a wallet another Telegram user.
var ErrTelegramChanged = errors.New("lnbits: the save would change the wallet's Telegram user")

// BeforeSave checks the stored row first (keepStored), then fills LimitsKey
// the first time a user is written: the decimal Telegram ID for a Telegram
// wallet (as keys were before account IDs), the account ID otherwise. A key
// that is already set is never changed.
func (u *User) BeforeSave(tx *gorm.DB) error {
	if err := u.keepStored(tx); err != nil {
		return err
	}
	if u.LimitsKey != "" {
		return nil
	}
	if u.Telegram != nil && u.Telegram.ID > 0 {
		u.LimitsKey = strconv.FormatInt(u.Telegram.ID, 10)
	} else if u.AccountID != "" {
		u.LimitsKey = u.AccountID
	}
	return nil
}

// keepStored stops a save of a stale copy from undoing a Telegram join.
// Most code saves a whole user it loaded earlier (UpdateUserRecord,
// GetUserBalance), so a copy loaded before the join would otherwise
// un-retire the old wallet or detach Telegram from the app wallet.
//   - A retired row is never overwritten.
//   - A row that has a Telegram user keeps it: a copy without one (loaded
//     before Telegram was attached) gets the stored one; a copy with another
//     Telegram ID is refused.
//
// It reads the row inside the save's own transaction. SELECT * keeps it
// working on old databases whose columns are not migrated yet.
func (u *User) keepStored(tx *gorm.DB) error {
	if u.Name == "" {
		return nil
	}
	var stored User
	res := tx.Session(&gorm.Session{NewDB: true}).Where("name = ?", u.Name).Limit(1).Find(&stored)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return nil
	}
	if stored.Retired() {
		return ErrWalletRetired
	}
	if stored.Telegram == nil || stored.Telegram.ID <= 0 {
		return nil
	}
	switch {
	case u.Telegram == nil || u.Telegram.ID <= 0:
		u.Telegram = stored.Telegram
	case u.Telegram.ID != stored.Telegram.ID:
		return ErrTelegramChanged
	}
	return nil
}

// from fiatjaf/lnurl-go
func (u User) LinkingKey(domain string) (*btcec.PrivateKey, *btcec.PublicKey) {
	seedHash := sha256.Sum256([]byte(
		fmt.Sprintf("lnurlkeyseed:%s:%s",
			domain, u.ID)))
	return btcec.PrivKeyFromBytes(seedHash[:])
}

func (u User) SignKeyAuth(domain string, k1hex string) (key string, sig string, err error) {
	// lnurl-auth: create a key based on the user id and sign with it
	sk, pk := u.LinkingKey(domain)

	k1, err := hex.DecodeString(k1hex)
	if err != nil {
		return "", "", fmt.Errorf("invalid k1 hex '%s': %w", k1hex, err)
	}

	signature := ecdsa.Sign(sk, k1)
	if err != nil {
		return "", "", fmt.Errorf("error signing k1: %w", err)
	}

	sig = hex.EncodeToString(signature.Serialize())
	key = hex.EncodeToString(pk.SerializeCompressed())

	return key, sig, nil
}

type SavingsPot struct {
	ID        string    `json:"id" gorm:"primaryKey"`
	UserID    string    `json:"user_id" gorm:"index"`
	Name      string    `json:"name"`
	Balance   int64     `json:"balance" gorm:"default:0;check:balance >= 0" validate:"min=0"`
	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
	User      *User     `gorm:"foreignKey:UserID;references:ID"`
}

type StandingOrder struct {
	ID                 string     `json:"id" gorm:"primaryKey"`
	UserID             string     `json:"user_id" gorm:"index"`
	PotName            string     `json:"pot_name"`
	DayOfMonth         int        `json:"day_of_month"`
	Amount             int64      `json:"amount"`
	Active             bool       `json:"active" gorm:"default:true"`
	LastExecutedAt     *time.Time `json:"last_executed_at"`
	ConsecutiveFailures int       `json:"consecutive_failures" gorm:"default:0"`
	CreatedAt          time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt          time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
}
