package database

import (
	"errors"
	"strconv"
	"strings"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"gorm.io/gorm"
)

// ErrAmbiguousUsername: more than one wallet has this username, because someone
// gave it up and another user took it. Only one of them still has it.
var ErrAmbiguousUsername = errors.New("username matches more than one wallet")

// FirstByUsername loads the wallet with a Telegram username into user. The
// result is the query's, as for First. It returns ErrAmbiguousUsername if more
// than one wallet has the name, so money can't reach its former owner.
func FirstByUsername(database *gorm.DB, username string, user *lnbits.User) (*gorm.DB, error) {
	var n int64
	where := "telegram_username = ? COLLATE NOCASE"
	if err := database.Model(&lnbits.User{}).Where(where, username).Count(&n).Error; err != nil {
		return nil, err
	}
	if n > 1 {
		return nil, ErrAmbiguousUsername
	}
	return database.Where(where, username).First(user), nil
}

func FindUser(database *gorm.DB, username string) (*lnbits.User, *gorm.DB) {
	// now check for the user
	user := &lnbits.User{}
	// check if "username" is actually the user ID
	tx := database
	if _, err := strconv.ParseInt(username, 10, 64); err == nil {
		// asume it's anon_id
		tx = database.Where("anon_id = ?", username).First(user)
	} else if strings.HasPrefix(username, "0x") {
		// asume it's anon_id_sha256
		tx = database.Where("anon_id_sha256 = ?", username).First(user)
	} else if strings.HasPrefix(username, "1x") {
		// asume it's uuid
		tx = database.Where("uuid = ?", username).First(user)
	} else {
		// assume it's a string @username
		found, err := FirstByUsername(database, username, user)
		if err != nil {
			tx = database.Session(&gorm.Session{NewDB: true})
			tx.AddError(err)
			return user, tx
		}
		tx = found
	}
	return user, tx
}

func FindUserSettings(user *lnbits.User, settingsTx *gorm.DB) (*lnbits.User, error) {
	// tx := bot.DB.Users.Preload("Settings").First(user)
	tx := settingsTx.First(user)
	if tx.Error != nil {
		return user, tx.Error
	}
	if user.Settings == nil {
		user.Settings = &lnbits.Settings{ID: user.ID}
	}
	return user, nil
}
