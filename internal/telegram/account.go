package telegram

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/str"
	uuid "github.com/satori/go.uuid"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// Every wallet has an account ID: a UUID the DCA backend and the bot both use
// for the member. For a wallet that belongs to a Telegram user it is a UUIDv5
// of the Telegram ID, so the DCA backend can work it out without asking:
//
//	account_id = uuidv5(namespace = AccountNamespace, name = "<telegram id in decimal>")
//
// Never change AccountNamespace: every existing account ID depends on it.

// AccountNamespace is the UUIDv5 namespace for account IDs of Telegram wallets.
var AccountNamespace = uuid.Must(uuid.FromString("484eb627-3584-4d97-af4a-5f90609c1f57"))

var accountIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TelegramAccountID is the account ID of the wallet of Telegram user id.
func TelegramAccountID(telegramID int64) string {
	return uuid.NewV5(AccountNamespace, strconv.FormatInt(telegramID, 10)).String()
}

// ParseAccountID returns s as a canonical (lower-case) account ID, or false
// if s is not a UUID in the 8-4-4-4-12 form.
func ParseAccountID(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !accountIDRe.MatchString(s) {
		return "", false
	}
	return s, true
}

// isTelegramAccountID reports whether id (canonical) is a version-5 UUID,
// the kind TelegramAccountID makes. App wallets never have one.
func isTelegramAccountID(id string) bool { return len(id) == 36 && id[14] == '5' }

// setAccountID gives user its account ID if it has none yet.
func setAccountID(user *lnbits.User) {
	if user.AccountID == "" && HasTelegram(user) {
		user.AccountID = TelegramAccountID(user.Telegram.ID)
	}
}

// GetUserByAccountID returns the user with this account ID, if they have a
// wallet.
func GetUserByAccountID(accountID string, bot TipBot) (*lnbits.User, error) {
	id, ok := ParseAccountID(accountID)
	if !ok {
		return nil, fmt.Errorf("invalid account ID")
	}
	// Two rows can share an account ID only if old data has two rows for one
	// Telegram user (then the unique index couldn't be built). Never pick one
	// of them: refuse, so money can't move on the wrong row.
	// A retired wallet (joined into an app wallet) keeps its account ID for
	// the record but is never found by it: nothing may pay into it.
	var users []lnbits.User
	tx := bot.DB.Users.Where("account_id = ? AND retired_at IS NULL", id).Limit(2).Find(&users)
	if tx.Error != nil {
		return nil, tx.Error
	}
	if len(users) == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	if len(users) > 1 {
		log.Errorf("[GetUserByAccountID] Account %s matches more than one user; refusing", id)
		return nil, ErrAmbiguousAccountID
	}
	user := &users[0]
	if !HasWallet(user) {
		return nil, fmt.Errorf("account %s has no wallet", id)
	}
	return user, nil
}

// GetUserByRef finds a user by a numeric Telegram ID or an account ID.
func GetUserByRef(ref string, bot TipBot) (*lnbits.User, error) {
	if id, ok := ParseAccountID(ref); ok {
		return GetUserByAccountID(id, bot)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(ref), 10, 64)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("not a Telegram ID or account ID")
	}
	return GetUserByTelegramID(n, bot)
}

const (
	accountIDIndex  = "idx_users_account_id"
	telegramIDIndex = "idx_users_telegram_id"
)

// migrateAccountIDs gives every Telegram wallet without one its account ID,
// then indexes the column. It runs on every start; once all rows have an ID
// it only runs the one query.
func migrateAccountIDs(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasColumn(&lnbits.User{}, "account_id") || !m.HasColumn(&lnbits.User{}, "limits_key") || !m.HasColumn(&lnbits.User{}, "retired_at") {
		if err := db.AutoMigrate(&lnbits.User{}); err != nil {
			return err
		}
	}
	// Before the account IDs, so a backfilled wallet gets one too.
	if err := backfillTelegramIDs(db); err != nil {
		return err
	}
	type row struct {
		Name       string
		TelegramID int64
	}
	var rows []row
	err := db.Model(&lnbits.User{}).
		Select("name, telegram_id").
		Where("(account_id IS NULL OR account_id = '') AND telegram_id > 0").
		Scan(&rows).Error
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		log.Infof("[migrateAccountIDs] Setting the account ID of %d user(s) ...", len(rows))
		err = db.Transaction(func(tx *gorm.DB) error {
			for _, r := range rows {
				// UpdateColumn: no hooks and no updated_at change.
				if err := tx.Model(&lnbits.User{}).Where("name = ?", r.Name).
					UpdateColumn("account_id", TelegramAccountID(r.TelegramID)).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	// limits_key: set once, never recomputed (see UserKey). Rows from before
	// it get today's key, so their existing counters still match.
	if err := db.Exec("UPDATE users SET limits_key = CAST(telegram_id AS TEXT) WHERE (limits_key IS NULL OR limits_key = '') AND telegram_id > 0").Error; err != nil {
		return err
	}
	if err := db.Exec("UPDATE users SET limits_key = account_id WHERE (limits_key IS NULL OR limits_key = '') AND account_id IS NOT NULL AND account_id <> ''").Error; err != nil {
		return err
	}
	// Chat lookups find a wallet by its Telegram ID (GetLnbitsUser).
	if err := db.Exec("CREATE INDEX IF NOT EXISTS " + telegramIDIndex + " ON users(telegram_id)").Error; err != nil {
		return err
	}
	// Unique, but only over rows that have one. If old data has two rows for
	// one Telegram user the unique index can't be built: fall back to a plain
	// index so lookups stay fast, and say so loudly.
	err = db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS " + accountIDIndex + " ON users(account_id) WHERE account_id IS NOT NULL AND account_id <> ''").Error
	if err != nil {
		log.Errorf("[migrateAccountIDs] Could not create a unique index on account_id (duplicate users?): %v", err)
		logDuplicateAccountIDs(db)
		return db.Exec("CREATE INDEX IF NOT EXISTS " + accountIDIndex + "_plain ON users(account_id)").Error
	}
	return nil
}

// backfillTelegramIDs sets telegram_id on Telegram wallets that only have it
// in their name (the old key), since chat lookups now go by telegram_id
// (GetLnbitsUser). Retired wallets are left alone, and so is a wallet whose
// name is already another row's telegram_id. Once done it finds nothing.
func backfillTelegramIDs(db *gorm.DB) error {
	var names []string
	err := db.Model(&lnbits.User{}).
		Where("(telegram_id IS NULL OR telegram_id = 0) AND retired_at IS NULL").
		Where("name <> '' AND name NOT GLOB '*[^0-9]*'").
		Pluck("name", &names).Error
	if err != nil || len(names) == 0 {
		return err
	}
	filled, skipped := 0, 0
	err = db.Transaction(func(tx *gorm.DB) error {
		for _, name := range names {
			id, err := strconv.ParseInt(name, 10, 64)
			if err != nil || id <= 0 {
				skipped++
				continue
			}
			var taken int64
			if err := tx.Model(&lnbits.User{}).Where("telegram_id = ?", id).Count(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				log.Warnf("[backfillTelegramIDs] Skipping wallet %s: Telegram ID %d is already on another wallet", name, id)
				skipped++
				continue
			}
			// UpdateColumn: no hooks and no updated_at change.
			res := tx.Model(&lnbits.User{}).
				Where("name = ? AND (telegram_id IS NULL OR telegram_id = 0) AND retired_at IS NULL", name).
				UpdateColumn("telegram_id", id)
			if res.Error != nil {
				return res.Error
			}
			filled += int(res.RowsAffected)
		}
		return nil
	})
	if err != nil {
		return err
	}
	log.Infof("[backfillTelegramIDs] Set the Telegram ID of %d wallet(s) from their name, skipped %d", filled, skipped)
	return nil
}

// HasTelegram reports whether u's wallet belongs to a Telegram user. A wallet
// made in the app (CreateAppWallet) has none.
func HasTelegram(u *lnbits.User) bool {
	return u != nil && u.Telegram != nil && u.Telegram.ID > 0
}

// TelegramIDOf is u's Telegram ID, or 0 for a wallet without Telegram.
func TelegramIDOf(u *lnbits.User) int64 {
	if !HasTelegram(u) {
		return 0
	}
	return u.Telegram.ID
}

// TelegramUsernameOf is u's Telegram username, or "".
func TelegramUsernameOf(u *lnbits.User) string {
	if !HasTelegram(u) {
		return ""
	}
	return u.Telegram.Username
}

// AccountIDOf is u's account ID, worked out from its Telegram ID if the
// record doesn't have it yet.
func AccountIDOf(u *lnbits.User) string {
	if u == nil {
		return ""
	}
	if u.AccountID != "" {
		return u.AccountID
	}
	if HasTelegram(u) {
		return TelegramAccountID(u.Telegram.ID)
	}
	return ""
}

// UserKey is the key for per-user state (limits, idempotency, rate limits,
// reservations): the wallet's stored LimitsKey. It is set when the wallet is
// first saved (the decimal Telegram ID for a Telegram wallet, the account ID
// for an app wallet) and never recomputed, so attaching Telegram to an app
// wallet keeps its daily usage and idempotency. The computed form is only a
// fallback for a record not yet backfilled. The two forms can't collide.
func UserKey(u *lnbits.User) string {
	if u != nil && u.LimitsKey != "" {
		return u.LimitsKey
	}
	if HasTelegram(u) {
		return strconv.FormatInt(u.Telegram.ID, 10)
	}
	return AccountIDOf(u)
}

// refKey is UserKey for a user named by Telegram ID or, without one, by
// account ID.
func refKey(telegramID int64, accountID string) string { return RefKey(telegramID, accountID) }

// RefKey is UserKey for a user named by Telegram ID and account ID, as a
// transaction records them.
func RefKey(telegramID int64, accountID string) string {
	if telegramID > 0 {
		return strconv.FormatInt(telegramID, 10)
	}
	return accountID
}

// UserLabel names u in logs and transfer memos: "@username" (or the Telegram
// name or ID) for a Telegram wallet, "app:<first part of the account ID>"
// otherwise.
func UserLabel(u *lnbits.User) string {
	if HasTelegram(u) {
		return GetUserStr(u.Telegram)
	}
	id := AccountIDOf(u)
	if len(id) > 8 {
		id = id[:8]
	}
	return "app:" + id
}

// UserLabelMd is UserLabel for a Markdown message.
func UserLabelMd(u *lnbits.User) string {
	if HasTelegram(u) {
		return GetUserStrMd(u.Telegram)
	}
	return str.MarkdownEscape(UserLabel(u))
}

// ResolveRecipient finds a bot user by account ID, numeric Telegram ID or
// Telegram username ("@" optional), the forms the send API's "to" takes.
func ResolveRecipient(identifier string, bot TipBot) (*lnbits.User, error) {
	id := strings.TrimPrefix(strings.TrimSpace(identifier), "@")
	if id == "" {
		// Never look up an empty username: it matches every wallet without one.
		return nil, ErrNoRecipient
	}
	if accountID, ok := ParseAccountID(id); ok {
		return GetUserByAccountID(accountID, bot)
	}
	if isTelegramID(id) {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return nil, err
		}
		return GetUserByTelegramID(n, bot)
	}
	return GetUserByTelegramUsername(id, bot)
}

// ApprovalRecipient finds the recipient of a send that waited for approval:
// by the account ID captured when it was requested, so a username that changed
// hands meanwhile can't redirect it. Requests saved before account IDs were
// captured (at most a day old) still resolve by identifier.
func ApprovalRecipient(accountID, identifier string, bot TipBot) (*lnbits.User, error) {
	if accountID != "" {
		return GetUserByAccountID(accountID, bot)
	}
	return ResolveRecipient(identifier, bot)
}

// ApprovalSender finds the sender of a send that waited for approval, like
// ApprovalRecipient: by the account ID captured at request time, else (older
// requests) by Telegram username.
func ApprovalSender(accountID, username string, bot TipBot) (*lnbits.User, error) {
	if accountID != "" {
		return GetUserByAccountID(accountID, bot)
	}
	return GetUserByTelegramUsername(username, bot)
}

// ErrNoRecipient: the recipient was blank (or only "@").
var ErrNoRecipient = errors.New("no recipient given")

// ErrAmbiguousAccountID: more than one user has this account ID.
var ErrAmbiguousAccountID = errors.New("account ID matches more than one user")

// logDuplicateAccountIDs names the account IDs held by more than one row,
// which GetUserByAccountID refuses until someone merges or removes them.
func logDuplicateAccountIDs(db *gorm.DB) {
	type dup struct {
		AccountID string
		N         int64
	}
	var dups []dup
	err := db.Model(&lnbits.User{}).
		Select("account_id, COUNT(*) AS n").
		Where("account_id IS NOT NULL AND account_id <> ''").
		Group("account_id").Having("COUNT(*) > 1").
		Scan(&dups).Error
	if err != nil {
		log.Errorf("[migrateAccountIDs] Could not list duplicate account IDs: %v", err)
		return
	}
	for _, d := range dups {
		log.Errorf("[migrateAccountIDs] Account %s is on %d users; lookups by it are refused until that is fixed", d.AccountID, d.N)
	}
}
