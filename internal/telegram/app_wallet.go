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
func lnbitsAppUsername(accountID string) string {
	return "a" + strings.ReplaceAll(accountID, "-", "")[:19]
}

// CreateAppWallet creates the wallet of an account without Telegram, or
// returns the one it already has (created is then false). accountID must be a
// canonical account ID that no Telegram wallet uses.
func (bot *TipBot) CreateAppWallet(accountID string) (u *lnbits.User, created bool, err error) {
	id, ok := ParseAccountID(accountID)
	if !ok || id != accountID {
		return nil, false, p2pErr("invalid_account_id", "account_id must be a lower-case UUID.")
	}
	// The same lock as P2PInit uses for a Telegram user, keyed by the account.
	mutex.Lock(id)
	defer mutex.Unlock(id)

	// Already there (a repeat, or a Telegram wallet with this account ID).
	existing, err := GetUserByAccountID(id, *bot)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		log.Errorf("[CreateAppWallet] Could not look up account %s: %v", id, err)
		return nil, false, p2pErr("wallet_unavailable", "Could not create the wallet. Try again.")
	}

	user := &lnbits.User{Name: id, AccountID: id}
	lnUser, err := bot.Client.CreateUserWithInitialWallet(lnbitsAppUsername(id),
		fmt.Sprintf("app %s", id), internal.Configuration.Lnbits.AdminId, "")
	if err != nil {
		log.Errorf("[CreateAppWallet] Could not create the LNbits user for %s: %v", id, err)
		return nil, false, p2pErr("wallet_unavailable", "Could not create the wallet. Try again.")
	}
	user.ID = lnUser.ID
	wallets, err := bot.Client.Wallets(*user)
	if err != nil || len(wallets) == 0 {
		log.Errorf("[CreateAppWallet] Could not read the new wallet of %s: %v", id, err)
		return nil, false, p2pErr("wallet_unavailable", "Could not create the wallet. Try again.")
	}
	user.Wallet = &wallets[0]
	user.AnonID = fmt.Sprint(str.Int32Hash(user.ID))
	user.AnonIDSha256 = str.AnonIdSha256(user)
	user.UUID = str.UUIDSha256(user)
	user.Initialized = true
	user.CreatedAt = time.Now()
	if err := UpdateUserRecord(user, *bot); err != nil {
		return nil, false, p2pErr("wallet_unavailable", "Could not save the wallet. Try again.")
	}
	log.Infof("[⭐️ app wallet] New wallet for account %s", id)
	return user, true, nil
}
