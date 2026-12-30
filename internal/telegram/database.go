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
	"sync"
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
	ID           uint  `gorm:"primaryKey;autoIncrement"`
	TelegramID   int64 `gorm:"index;uniqueIndex:idx_referral_user_code"`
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
	tx, err := database.FirstByUsername(bot.DB.Users, toUserStrWithoutAt, toUserDb)
	if err != nil {
		log.Errorf("[GetUserByTelegramUsername] @%s: %v", toUserStrWithoutAt, err)
		return nil, err
	}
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

func getCachedUser(u *tb.User, bot TipBot) (*lnbits.User, error) {
	user := &lnbits.User{Name: strconv.FormatInt(u.ID, 10)}
	if us, err := bot.Cache.Get(user.Name); err == nil {
		return us.(*lnbits.User), nil
	}
	user.Telegram = u
	return user, gorm.ErrRecordNotFound
}

// GetLnbitsUser will not update the user in Database.
// this is required, because fetching lnbits.User from a incomplete tb.User
// will update the incomplete (partial) user in storage.
// this function will accept users like this:
// &tb.User{ID: toId, Username: username}
// without updating the user in storage.
func GetLnbitsUser(u *tb.User, bot TipBot) (*lnbits.User, error) {
	user := &lnbits.User{Name: strconv.FormatInt(u.ID, 10)}
	tx := bot.DB.Users.First(user)
	if tx.Error != nil {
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

func GetLnbitsUserWithSettings(u *tb.User, bot TipBot) (*lnbits.User, error) {
	user := &lnbits.User{Name: strconv.FormatInt(u.ID, 10)}
	tx := bot.DB.Users.Preload("Settings").First(user)
	if tx.Error != nil {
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
	loaded := false
	if user, err = getCachedUser(u, bot); err != nil {
		user, err = GetLnbitsUser(u, bot)
		if err != nil {
			return user, err
		}
		loaded = true
		updateCachedUser(user, bot)
	}
	if telegramUserChanged(u, user.Telegram) {
		// update possibly changed user details in Database
		user.Telegram = u
		err = saveUser(user, bot, true)
		if err != nil {
			log.Warnln(fmt.Sprintf("[UpdateUserRecord] %s", err.Error()))
		}
	} else if loaded && u.Username != "" {
		// Also clears duplicates from before usernames were taken over.
		userRowMu.Lock()
		takeUsername(user.Name, u.Username, bot)
		userRowMu.Unlock()
	}
	return user, err
}

func updateCachedUser(apiUser *lnbits.User, bot TipBot) {
	bot.Cache.Set(apiUser.Name, apiUser, &store.Options{Expiration: 1 * time.Minute})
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

// userRowMu makes "read the row, then save it" one step, so a save can't undo a
// ban or a username change that happens in between.
var userRowMu sync.Mutex

// takeUsername clears username from every wallet but name's. Telegram usernames
// are unique, so once Telegram says who has it now, any other row is out of
// date and money sent to the name must not reach it. Callers hold userRowMu.
func takeUsername(name, username string, bot TipBot) {
	var others []string
	err := bot.DB.Users.Model(&lnbits.User{}).
		Where("telegram_username = ? COLLATE NOCASE AND name <> ?", username, name).Pluck("name", &others).Error
	if err != nil {
		log.Errorf("[takeUsername] Could not look up @%s: %v", username, err)
		return
	}
	if len(others) == 0 {
		return
	}
	if err := bot.DB.Users.Model(&lnbits.User{}).Where("name IN ?", others).
		UpdateColumn("telegram_username", "").Error; err != nil {
		log.Errorf("[takeUsername] Could not clear @%s from %v: %v", username, others, err)
		return
	}
	for _, o := range others {
		dropCachedUser(o, bot)
	}
	log.Warnf("[takeUsername] @%s now belongs to %s; cleared it from %v", username, name, others)
}

// SetUserBanned bans or unbans a user. Banning also makes the stored admin key
// unusable by prefixing it with "banned_" and the reason. Only these columns
// are written.
func SetUserBanned(user *lnbits.User, banned bool, reason string, bot TipBot) error {
	if user == nil || user.Wallet == nil {
		return fmt.Errorf("user has no wallet")
	}
	userRowMu.Lock()
	defer userRowMu.Unlock()
	row, found, err := loadUserRow(user.Name, bot)
	if err != nil {
		return err
	}
	if !found {
		return gorm.ErrRecordNotFound
	}
	// the key itself is the part after the last "_"
	key := row.WalletAdminkey[strings.LastIndex(row.WalletAdminkey, "_")+1:]
	if banned {
		if reason != "" {
			key = reason + "_" + key
		}
		key = "banned_" + key
	}
	err = bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", user.Name).
		UpdateColumns(map[string]interface{}{"banned": banned, "wallet_adminkey": key, "updated_at": time.Now()}).Error
	if err != nil {
		return err
	}
	user.Banned, user.Wallet.Adminkey = banned, key
	dropCachedUser(user.Name, bot)
	return nil
}

func dropCachedUser(name string, bot TipBot) {
	if bot.Cache.GoCacheStore != nil {
		bot.Cache.Delete(name)
	}
}

// userRow is the part of a stored user that a save must not overwrite.
type userRow struct {
	Banned           bool
	WalletAdminkey   string
	TelegramUsername string
}

func loadUserRow(name string, bot TipBot) (row userRow, found bool, err error) {
	var rows []userRow
	err = bot.DB.Users.Model(&lnbits.User{}).
		Select("banned, wallet_adminkey, telegram_username").Where("name = ?", name).Limit(1).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return row, false, err
	}
	return rows[0], true, nil
}

// UpdateUserRecord saves user. It keeps the stored ban (only SetUserBanned
// changes it) and the stored username (only GetUser changes it), because user
// may have been loaded before either changed.
func UpdateUserRecord(user *lnbits.User, bot TipBot) error {
	return saveUser(user, bot, false)
}

// saveUser is UpdateUserRecord. liveTelegram says that user.Telegram just came
// from Telegram, so its username is the current one.
func saveUser(user *lnbits.User, bot TipBot, liveTelegram bool) error {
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

	userRowMu.Lock()
	defer userRowMu.Unlock()
	row, found, err := loadUserRow(user.Name, bot)
	if err != nil {
		log.Errorf("[UpdateUserRecord] Could not read the stored user %s: %v", user.Name, err)
		return err
	}
	if found {
		if user.Wallet != nil && row.WalletAdminkey != "" &&
			(row.Banned || strings.Contains(row.WalletAdminkey, "_") || Banned(user)) {
			user.Wallet.Adminkey = row.WalletAdminkey
		}
		user.Banned = row.Banned
	}
	if user.Telegram != nil {
		if found && !liveTelegram && user.Telegram.Username != row.TelegramUsername {
			tg := *user.Telegram // may be shared with the update being handled
			tg.Username = row.TelegramUsername
			user.Telegram = &tg
		} else if user.Telegram.Username != "" && (!found || liveTelegram) {
			takeUsername(user.Name, user.Telegram.Username, bot)
		}
	}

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
