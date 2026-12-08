package telegram

import (
	"errors"
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// The DCA backend works these out on its own, so they must never change.
// Checked with Python: uuid.uuid5(UUID("484eb627-3584-4d97-af4a-5f90609c1f57"), "111").
func TestTelegramAccountIDVectors(t *testing.T) {
	for id, want := range map[int64]string{
		111:       "5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db",
		123456789: "59606dd9-7d92-5754-88de-3fc0ad8e251d",
	} {
		if got := TelegramAccountID(id); got != want {
			t.Errorf("TelegramAccountID(%d) = %s, want %s", id, got, want)
		}
	}
}

func TestParseAccountID(t *testing.T) {
	for in, want := range map[string]string{
		"5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db":   "5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db",
		"5E687C9E-1A1F-5F4C-8F72-A92E9E6E07DB":   "5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db",
		" 5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db ": "5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db",
		"5e687c9e1a1f5f4c8f72a92e9e6e07db":       "",
		"{5e687c9e-1a1f-5f4c-8f72-a92e9e6e07db}": "",
		"111":                                    "",
		"alice":                                  "",
		"":                                       "",
	} {
		got, ok := ParseAccountID(in)
		if got != want || ok != (want != "") {
			t.Errorf("ParseAccountID(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestMigrateAccountIDs(t *testing.T) {
	bot := p2pTestBot(t) // user 111, created without an account ID
	db := bot.DB.Users
	noTelegram := &lnbits.User{Name: "no-tg", ID: "lnb-2", Wallet: &lnbits.Wallet{ID: "w2"}}
	if err := db.Create(noTelegram).Error; err != nil {
		t.Fatal(err)
	}
	// A database from before account IDs has no column yet.
	if err := db.Migrator().DropColumn(&lnbits.User{}, "account_id"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the second run finds nothing to do
		if err := migrateAccountIDs(db); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	u, err := GetUserByAccountID(TelegramAccountID(111), *bot)
	if err != nil || u.Telegram.ID != 111 {
		t.Fatalf("lookup by account ID: %v %+v", err, u)
	}
	var other lnbits.User
	db.First(&other, "name = ?", "no-tg")
	if other.AccountID != "" {
		t.Fatalf("a wallet without Telegram got account ID %q", other.AccountID)
	}
	if !db.Migrator().HasIndex(&lnbits.User{}, accountIDIndex) {
		t.Fatal("no unique index on account_id")
	}
	// The index is unique over rows that have an ID.
	dup := &lnbits.User{Name: "dup", AccountID: TelegramAccountID(111), Wallet: &lnbits.Wallet{ID: "w3"}}
	if err := db.Create(dup).Error; err == nil {
		t.Fatal("duplicate account ID accepted")
	}

	// Lookups by either form.
	for _, ref := range []string{"111", TelegramAccountID(111), "5E687C9E-1A1F-5F4C-8F72-A92E9E6E07DB"} {
		if u, err := GetUserByRef(ref, *bot); err != nil || u.Telegram.ID != 111 {
			t.Errorf("GetUserByRef(%q): %v", ref, err)
		}
	}
	for _, ref := range []string{"", "0", "-5", "alice", TelegramAccountID(999)} {
		if _, err := GetUserByRef(ref, *bot); err == nil {
			t.Errorf("GetUserByRef(%q) found a user", ref)
		}
	}
	if u, err := bot.P2PResolve(TelegramAccountID(111)); err != nil || u.Telegram.ID != 111 {
		t.Fatalf("P2PResolve by account ID: %v", err)
	}
}

func TestSetAccountID(t *testing.T) {
	u := &lnbits.User{Telegram: &tb.User{ID: 111}}
	setAccountID(u)
	if u.AccountID != TelegramAccountID(111) {
		t.Fatalf("got %q", u.AccountID)
	}
	kept := &lnbits.User{AccountID: "kept", Telegram: &tb.User{ID: 111}}
	setAccountID(kept)
	if kept.AccountID != "kept" {
		t.Fatal("an existing account ID was replaced")
	}
	none := &lnbits.User{}
	setAccountID(none)
	if none.AccountID != "" {
		t.Fatal("a wallet without Telegram got an account ID")
	}
}

// When old data stops the unique index, a lookup by an account ID that two
// rows share is refused rather than picking one of them.
func TestGetUserByAccountIDRefusesDuplicates(t *testing.T) {
	bot := p2pTestBot(t) // user 111
	db := bot.DB.Users
	if err := db.Migrator().DropColumn(&lnbits.User{}, "account_id"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().AddColumn(&lnbits.User{}, "AccountID"); err != nil {
		t.Fatal(err)
	}
	twin := &lnbits.User{Name: "twin", ID: "lnb-twin", Telegram: &tb.User{ID: 111}, Wallet: &lnbits.Wallet{ID: "w-twin"}}
	if err := db.Create(twin).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateAccountIDs(db); err != nil {
		t.Fatal(err)
	}
	if db.Migrator().HasIndex(&lnbits.User{}, accountIDIndex) {
		t.Fatal("unique index built over duplicate rows")
	}
	if _, err := GetUserByAccountID(TelegramAccountID(111), *bot); !errors.Is(err, ErrAmbiguousAccountID) {
		t.Fatalf("got %v, want ErrAmbiguousAccountID", err)
	}
}
