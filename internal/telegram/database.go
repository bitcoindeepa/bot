package telegram

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"os"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/database"
	"github.com/LightningTipBot/LightningTipBot/internal/str"

	"github.com/eko/gocache/store"

	"github.com/LightningTipBot/LightningTipBot/internal"

	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/tidwall/buntdb"

	log "github.com/sirupsen/logrus"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Databases struct {
	Users        *gorm.DB
	Transactions *gorm.DB
	Groups       *gorm.DB
	Referrals    *gorm.DB
}

type ReferralEntry struct {
	ID           uint   `gorm:"primaryKey;autoIncrement"`
	TelegramID   int64  `gorm:"index;uniqueIndex:idx_referral_user_code"`
	Username     string
	ReferralCode string `gorm:"uniqueIndex:idx_referral_user_code"`
	CreatedAt    time.Time
}

// migrateReferrals brings the referrals table up to the current schema.
//
// Older versions inserted a new row every time a user opened a referral link,
// so a table can hold several rows for the same user and code. Those are
// collapsed to the most recent one first: AutoMigrate then adds the unique
// index on (telegram_id, referral_code), which would fail on duplicates and
// stop the bot from starting.
func migrateReferrals(db *gorm.DB) error {
	if db.Migrator().HasTable(&ReferralEntry{}) {
		latest := db.Model(&ReferralEntry{}).Select("MAX(id)").Group("telegram_id, referral_code")
		if err := db.Where("id NOT IN (?)", latest).Delete(&ReferralEntry{}).Error; err != nil {
			return fmt.Errorf("remove duplicate referral entries: %w", err)
		}
	}
	return db.AutoMigrate(&ReferralEntry{})
}

// RecordReferral saves that a user opened the bot with a referral code. A
// repeat click by the same user with the same code refreshes the existing row
// instead of adding another, so a user cannot inflate a code's count.
func RecordReferral(db *gorm.DB, entry ReferralEntry) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "telegram_id"}, {Name: "referral_code"}},
		DoUpdates: clause.AssignmentColumns([]string{"username", "created_at"}),
	}).Create(&entry).Error
}

const (
	JoinTicketIndex             = "join-ticket:*"
	MessageOrderedByReplyToFrom = "message.reply_to_message.from.id"
	TipTooltipKeyPattern        = "tip-tool-tip:*"
)

func createBunt(file string) *storage.DB {
	t1 := time.Now()
	// create bunt database
	bunt := storage.NewBunt(file)
	log.Infof("[blunt] loaded file in %s", time.Since(t1))
	// create bunt database index for ascending (searching) TipTooltips
	err := bunt.CreateIndex(MessageOrderedByReplyToFrom, TipTooltipKeyPattern, buntdb.IndexJSON(MessageOrderedByReplyToFrom))
	log.Infof("[blunt] index 1 created in %s", time.Since(t1))

	if err != nil {
		panic(err)
	}
	err = bunt.CreateIndex("join-ticket", JoinTicketIndex, buntdb.IndexString)
	log.Infof("[blunt] index 2 created in %s", time.Since(t1))
	if err != nil {
		panic(err)
	}
	log.Infof("[blunt] total time: %s", time.Since(t1))
	return bunt
}

func ColumnMigrationTasks(db *gorm.DB) error {
	var err error
	// anon_id migration (2021-11-01)
	if !db.Migrator().HasColumn(&lnbits.User{}, "anon_id") {
		// first we need to auto migrate the user. This will create anon_id column
		err = db.AutoMigrate(&lnbits.User{})
		if err != nil {
			panic(err)
		}
		log.Info("Running anon_id database migrations ...")
		// run the migration on anon_id
		err = database.MigrateAnonIdInt32Hash(db)
	}

	// anon_id_sha256 migration (2022-01-01)
	if !db.Migrator().HasColumn(&lnbits.User{}, "anon_id_sha256") {
		// first we need to auto migrate the user. This will create anon_id column
		err = db.AutoMigrate(&lnbits.User{})
		if err != nil {
			panic(err)
		}
		log.Info("Running anon_id_sha256 database migrations ...")
		// run the migration on anon_id
		err = database.MigrateAnonIdSha265Hash(db)
	}

	// uuid migration (2022-02-11)
	if !db.Migrator().HasColumn(&lnbits.User{}, "uuid") {
		// first we need to auto migrate the user. This will create uuid column
		err = db.AutoMigrate(&lnbits.User{})
		if err != nil {
			panic(err)
		}
		log.Info("Running UUID database migrations ...")
		// run the migration on uuid
		err = database.MigrateUUIDSha265Hash(db)
	}

	// account_id (2026-12): set for every Telegram wallet that has none yet
	if err == nil {
		err = migrateAccountIDs(db)
	}

	// todo -- add more database field migrations here in the future
	return err
}

func AutoMigration() *Databases {
	orm, err := gorm.Open(sqlite.Open(internal.Configuration.Database.DbPath), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, FullSaveAssociations: true})
	if err != nil {
		panic("Initialize orm failed.")
	}
	err = ColumnMigrationTasks(orm)
	if err != nil {
		panic(err)
	}
	err = orm.AutoMigrate(&lnbits.User{})
	if err != nil {
		panic(err)
	}
	err = orm.AutoMigrate(&lnbits.SavingsPot{})
	if err != nil {
		panic(err)
	}
	err = orm.AutoMigrate(&lnbits.StandingOrder{})
	if err != nil {
		panic(err)
	}

	txLogger, err := gorm.Open(sqlite.Open(internal.Configuration.Database.TransactionsPath), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, FullSaveAssociations: true})
	if err != nil {
		panic("Initialize orm failed.")
	}
	err = txLogger.AutoMigrate(&Transaction{})
	if err != nil {
		panic(err)
	}

	groupsDb, err := gorm.Open(sqlite.Open(internal.Configuration.Database.GroupsDbPath), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, FullSaveAssociations: true})
	if err != nil {
		panic("Initialize orm failed.")
	}
	err = groupsDb.AutoMigrate(&Group{})
	if err != nil {
		panic(err)
	}

	referralsDbPath := internal.Configuration.Database.ReferralsDbPath
	if referralsDbPath == "" {
		referralsDbPath = "data/referrals.db"
	}
	referralsDb, err := gorm.Open(sqlite.Open(referralsDbPath), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	if err != nil {
		panic("Initialize referrals orm failed.")
	}
	err = migrateReferrals(referralsDb)
	if err != nil {
		panic(err)
	}

	return &Databases{
		Users:        orm,
		Transactions: txLogger,
		Groups:       groupsDb,
		Referrals:    referralsDb,
	}
}

func GetUserByTelegramUsername(toUserStrWithoutAt string, bot TipBot) (*lnbits.User, error) {
	toUserDb := &lnbits.User{}
	// An empty username would match every wallet without one (app wallets,
	// Telegram users who never set one): never look it up.
	if strings.TrimSpace(toUserStrWithoutAt) == "" {
		return nil, fmt.Errorf("[GetUserByTelegramUsername] empty username")
	}
	// return error if username is too long
	if len(toUserStrWithoutAt) > 100 {
		return nil, fmt.Errorf("[GetUserByTelegramUsername] Telegram username is too long: %s..", toUserStrWithoutAt[:100])
	}
	tx := bot.DB.Users.Where("telegram_username = ? COLLATE NOCASE", toUserStrWithoutAt).First(toUserDb)
	if tx.Error != nil || toUserDb.Wallet == nil {
		err := tx.Error
		if toUserDb.Wallet == nil {
			err = fmt.Errorf("%s | user @%s has no wallet", tx.Error, toUserStrWithoutAt)
		}
		return nil, err
	}
	return toUserDb, nil
}

// GetUserByTelegramID retrieves a user by their Telegram ID
func GetUserByTelegramID(telegramID int64, bot TipBot) (*lnbits.User, error) {
	toUserDb := &lnbits.User{}
	tx := bot.DB.Users.Where("telegram_id = ?", telegramID).First(toUserDb)
	if tx.Error != nil || toUserDb.Wallet == nil {
		err := tx.Error
		if toUserDb.Wallet == nil {
			err = fmt.Errorf("%s | user with ID %d has no wallet", tx.Error, telegramID)
		}
		return nil, err
	}
	return toUserDb, nil
}

// telegramCacheKey is the cache key of the wallet of Telegram user id.
func telegramCacheKey(id int64) string { return "tg-user:" + strconv.FormatInt(id, 10) }

func getCachedUser(u *tb.User, bot TipBot) (*lnbits.User, error) {
	if us, err := bot.Cache.Get(telegramCacheKey(u.ID)); err == nil {
		return us.(*lnbits.User), nil
	}
	return &lnbits.User{Name: strconv.FormatInt(u.ID, 10), Telegram: u}, gorm.ErrRecordNotFound
}

// forgetCachedUser drops the cached wallet of Telegram user id.
func forgetCachedUser(id int64, bot TipBot) {
	if bot.Cache.GoCacheStore != nil {
		bot.Cache.Delete(telegramCacheKey(id))
	}
}

// GetLnbitsUser will not update the user in Database.
// this is required, because fetching lnbits.User from a incomplete tb.User
// will update the incomplete (partial) user in storage.
// this function will accept users like this:
// &tb.User{ID: toId, Username: username}
// without updating the user in storage.
//
// The wallet is found by its Telegram ID, not by its database key: a wallet
// made in the app keeps its key (the account ID) when Telegram is attached to
// it (JoinTelegramWallet), and the user's old Telegram wallet, whose key is
// the Telegram ID, is retired with its Telegram ID cleared.
func GetLnbitsUser(u *tb.User, bot TipBot) (*lnbits.User, error) {
	user := &lnbits.User{}
	tx := bot.DB.Users.Where("telegram_id = ?", u.ID).First(user)
	if tx.Error != nil {
		user.Name = strconv.FormatInt(u.ID, 10)
		errmsg := fmt.Sprintf("[GetUser] Couldn't fetch %s from Database: %s", GetUserStr(u), tx.Error.Error())
		log.Warnln(errmsg)
		if bot.ErrorLogger != nil {
			bot.ErrorLogger.LogDatabaseError(tx.Error, "GetLnbitsUser", u)
		}
		user.Telegram = u
		return user, tx.Error
	}
	// todo -- unblock this !
	return user, nil
}

// GetLnbitsUserWithSettings is GetLnbitsUser with the user's settings.
func GetLnbitsUserWithSettings(u *tb.User, bot TipBot) (*lnbits.User, error) {
	user := &lnbits.User{}
	tx := bot.DB.Users.Preload("Settings").Where("telegram_id = ?", u.ID).First(user)
	if tx.Error != nil {
		user.Name = strconv.FormatInt(u.ID, 10)
		errmsg := fmt.Sprintf("[GetLnbitsUserWithSettings] Couldn't fetch %s from Database: %s", GetUserStr(u), tx.Error.Error())
		log.Warnln(errmsg)
		if bot.ErrorLogger != nil {
			bot.ErrorLogger.LogDatabaseError(tx.Error, "GetLnbitsUserWithSettings", u)
		}
		user.Telegram = u
		return user, tx.Error
	}
	if user.Settings == nil {
		user.Settings = &lnbits.Settings{ID: user.ID}
	}
	return user, nil
}

// GetUser from Telegram user. Update the user if user information changed.
func GetUser(u *tb.User, bot TipBot) (*lnbits.User, error) {
	var user *lnbits.User
	var err error
	if user, err = getCachedUser(u, bot); err != nil {
		user, err = GetLnbitsUser(u, bot)
		if err != nil {
			return user, err
		}
		updateCachedUser(user, bot)
	}
	if telegramUserChanged(u, user.Telegram) {
		// update possibly changed user details in Database
		user.Telegram = u
		err = UpdateUserRecord(user, bot)
		if err != nil {
			log.Warnln(fmt.Sprintf("[UpdateUserRecord] %s", err.Error()))
		}
	}
	return user, err
}

// updateCachedUser caches a Telegram user's wallet for GetUser. Wallets
// without Telegram aren't looked up by GetUser, so they aren't cached.
func updateCachedUser(apiUser *lnbits.User, bot TipBot) {
	if !HasTelegram(apiUser) || apiUser.Retired() {
		return
	}
	bot.Cache.Set(telegramCacheKey(apiUser.Telegram.ID), apiUser, &store.Options{Expiration: 1 * time.Minute})
}

func telegramUserChanged(apiUser, stateUser *tb.User) bool {
	if reflect.DeepEqual(apiUser, stateUser) {
		return false
	}
	return true
}
func debugStack() {
	stack := debug.Stack()
	go func() {
		hasher := sha1.New()
		hasher.Write(stack)
		sha := base64.URLEncoding.EncodeToString(hasher.Sum(nil))
		fo, err := os.Create(fmt.Sprintf("trace_%s.txt", sha))
		log.Infof("[debugStack] ⚠️ Writing stack trace to %s", fmt.Sprintf("trace_%s.txt", sha))
		if err != nil {
			panic(err)
		}
		defer func() {
			if err := fo.Close(); err != nil {
				panic(err)
			}
		}()
		w := bufio.NewWriter(fo)
		if _, err := w.Write(stack); err != nil {
			panic(err)
		}

		if err = w.Flush(); err != nil {
			panic(err)
		}
	}()
}
func UpdateUserRecord(user *lnbits.User, bot TipBot) error {
	user.UpdatedAt = time.Now()

	// There is a weird bug that makes the AnonID vanish. This is a workaround.
	// TODO -- Remove this after empty anon id bug is identified
	if user.AnonIDSha256 == "" {
		debugStack()
		user.AnonIDSha256 = str.AnonIdSha256(user)
		log.Errorf("[UpdateUserRecord] AnonIDSha256 empty! Setting to: %s", user.AnonIDSha256)
	}
	// TODO -- Remove this after empty anon id bug is identified
	if user.AnonID == "" {
		debugStack()
		user.AnonID = fmt.Sprint(str.Int32Hash(user.ID))
		log.Errorf("[UpdateUserRecord] AnonID empty! Setting to: %s", user.AnonID)
	}
	// TODO -- Remove this after empty anon id bug is identified
	if user.UUID == "" {
		debugStack()
		user.UUID = str.UUIDSha256(user)
		log.Errorf("[UpdateUserRecord] UUID empty! Setting to: %s", user.UUID)
	}

	// A user saved from an object loaded before it had an account ID keeps
	// the same ID the migration gives it.
	setAccountID(user)

	tx := bot.DB.Users.Save(user)
	if tx.Error != nil {
		errmsg := fmt.Sprintf("[UpdateUserRecord] Error: Couldn't update %s's info in Database.", GetUserStr(user.Telegram))
		log.Errorln(errmsg)
		if bot.ErrorLogger != nil {
			bot.ErrorLogger.LogDatabaseError(tx.Error, "UpdateUserRecord", user.Telegram)
		}
		return tx.Error
	}
	log.Tracef("[UpdateUserRecord] Records of user %s updated.", GetUserStr(user.Telegram))
	if bot.Cache.GoCacheStore != nil {
		updateCachedUser(user, bot)
	}
	return nil
}
