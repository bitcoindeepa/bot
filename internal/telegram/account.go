package telegram

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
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

// setAccountID gives user its account ID if it has none yet.
func setAccountID(user *lnbits.User) {
	if user.AccountID == "" && user.Telegram != nil && user.Telegram.ID > 0 {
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
	var users []lnbits.User
	tx := bot.DB.Users.Where("account_id = ?", id).Limit(2).Find(&users)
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
	if user.Wallet == nil {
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

const accountIDIndex = "idx_users_account_id"

// migrateAccountIDs gives every Telegram wallet without one its account ID,
// then indexes the column. It runs on every start; once all rows have an ID
// it only runs the one query.
func migrateAccountIDs(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&lnbits.User{}, "account_id") {
		if err := db.AutoMigrate(&lnbits.User{}); err != nil {
			return err
		}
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
