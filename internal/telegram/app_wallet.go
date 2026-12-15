package telegram

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/runtime/mutex"
	"github.com/LightningTipBot/LightningTipBot/internal/str"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// A wallet made in the app belongs to an account, not to a Telegram user: the
// DCA backend creates it for a member who signed in without Telegram. Its
// database key (Name) is the account ID and Telegram is nil, so nothing can
// reach it from the bot chat. Money moves, balance and history work as for
// any wallet; the bot just has nobody to message about them.

// lnbitsAppUsername is the LNbits username of an app wallet. LNbits allows
// at most 20 letters, digits, "." and "_", so it is "a" plus the first 19 hex
// digits of the account ID. It can't clash with a Telegram wallet, whose
// LNbits username is its numeric Telegram ID.
//
// The DCA backend issues version-4 (random) account IDs, so those 19 digits
// hold about 72 random bits. A time-ordered UUID (v7) would leave only ~22
// random bits in them: change this before the backend ever switches.
func lnbitsAppUsername(accountID string) string {
	return "a" + strings.ReplaceAll(accountID, "-", "")[:19]
}

// ValidAppAccountID reports whether an account without Telegram can have this ID:
// canonical, and not a version-5 UUID.
func ValidAppAccountID(accountID string) bool {
	id, ok := ParseAccountID(accountID)
	return ok && id == accountID && id[14] != '5'
}

// CreateAppWallet creates the wallet of an account without Telegram, or
// returns the one it already has (created is then false). accountID must be a
// canonical account ID and not a version-5 UUID: those are Telegram wallets'
// (TelegramAccountID), and taking one would block that Telegram user's wallet.
//
// It is safe to retry. The LNbits user is saved as soon as LNbits makes it,
// so a create that failed after that resumes with the same LNbits user
// instead of asking LNbits for a second one with the same username.
func (bot *TipBot) CreateAppWallet(accountID string) (u *lnbits.User, created bool, err error) {
	id := accountID
	if !ValidAppAccountID(id) {
		return nil, false, p2pErr("invalid_account_id", "account_id must be a lower-case UUID, not version 5.")
	}
	unavailable := p2pErr("wallet_unavailable", "Could not create the wallet. Try again.")
	// The same lock as P2PInit uses for a Telegram user, keyed by the account.
	mutex.Lock(id)
	defer mutex.Unlock(id)

	user := &lnbits.User{}
	err = bot.DB.Users.Where("account_id = ?", id).First(user).Error
	switch {
	case err == nil && (HasTelegram(user) || HasWallet(user)):
		return user, false, nil // a repeat
	case err == nil:
		// An earlier create stopped after LNbits made the user: finish it.
		log.Warnf("[CreateAppWallet] Finishing the wallet of %s (LNbits user %s)", id, user.ID)
	case errors.Is(err, gorm.ErrRecordNotFound):
		lnUser, err := bot.Client.CreateUserWithInitialWallet(lnbitsAppUsername(id),
			fmt.Sprintf("app %s", id), internal.Configuration.Lnbits.AdminId, "")
		if lnUser.ID == "" {
			log.Errorf("[CreateAppWallet] Could not create the LNbits user for %s: %v", id, err)
			return nil, false, unavailable
		}
		if err != nil {
			// LNbits made the user but a later step (its wallet) failed. Keep it.
			log.Warnf("[CreateAppWallet] LNbits user %s for %s is not ready: %v", lnUser.ID, id, err)
		}
		// Saved without a wallet: lookups skip it (HasWallet) until it is done.
		user = &lnbits.User{Name: id, AccountID: id, ID: lnUser.ID, Wallet: &lnbits.Wallet{}, CreatedAt: time.Now()}
		if err := bot.DB.Users.Create(user).Error; err != nil {
			log.Errorf("[CreateAppWallet] Could not save LNbits user %s for %s: %v", user.ID, id, err)
			return nil, false, unavailable
		}
	default:
		log.Errorf("[CreateAppWallet] Could not look up account %s: %v", id, err)
		return nil, false, unavailable
	}

	wallets, err := bot.Client.Wallets(*user)
	if err != nil || len(wallets) == 0 {
		log.Errorf("[CreateAppWallet] Could not read the wallet of %s (LNbits user %s): %v", id, user.ID, err)
		return nil, false, unavailable
	}
	user.Wallet = &wallets[0]
	// A first try that stopped before LNbits' rename leaves its default name.
	// Only cosmetic, so a failure is logged and the wallet is still finished.
	if name := fmt.Sprintf("app %s", id); user.Wallet.Name != name {
		if err := bot.Client.RenameWallet(*user.Wallet, name); err != nil {
			log.Warnf("[CreateAppWallet] Could not name the wallet of %s (LNbits user %s): %v", id, user.ID, err)
		} else {
			user.Wallet.Name = name
		}
	}
	user.AnonID = fmt.Sprint(str.Int32Hash(user.ID))
	user.AnonIDSha256 = str.AnonIdSha256(user)
	user.UUID = str.UUIDSha256(user)
	user.Initialized = true
	if err := UpdateUserRecord(user, *bot); err != nil {
		log.Errorf("[CreateAppWallet] Could not save the wallet of %s (LNbits user %s): %v", id, user.ID, err)
		return nil, false, unavailable
	}
	log.Infof("[⭐️ app wallet] New wallet for account %s", id)
	return user, true, nil
}

// HasWallet reports whether u has a usable LNbits wallet.
func HasWallet(u *lnbits.User) bool {
	return u.Wallet != nil && u.Wallet.ID != "" && u.Wallet.Adminkey != ""
}
