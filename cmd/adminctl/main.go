// Command adminctl provisions admin accounts. This is the only way to
// create one — there is deliberately no public HTTP admin-signup endpoint
// (see internal/platform/adminauth), since admin credentials gate wallet
// config, compliance decisions, and manual settlement.
//
// It also produces the HD wallet .env values (v1's format): -init-wallet
// makes a new mnemonic, -encrypt-seed encrypts one read from stdin.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/config"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

func main() {
	email := flag.String("email", "", "admin email (required, unless -init-wallet)")
	password := flag.String("password", "", "admin password (optional — a random one is generated and printed once if omitted)")
	initWallet := flag.Bool("init-wallet", false, "generate a new HD wallet mnemonic and print its HD_SEED_PHRASE_ENCRYPTED value (stores nothing)")
	encryptSeed := flag.Bool("encrypt-seed", false, "read an existing mnemonic from stdin and print its HD_SEED_PHRASE_ENCRYPTED value (stores nothing)")
	flag.Parse()

	if *initWallet || *encryptSeed {
		if err := runSeedValues(*initWallet); err != nil {
			log.Fatal(err)
		}
		return
	}

	if *email == "" {
		fmt.Fprintln(os.Stderr, "usage: adminctl -email=you@example.com [-password=...]\n   or: adminctl -init-wallet\n   or: adminctl -encrypt-seed")
		os.Exit(1)
	}

	if err := run(*email, *password); err != nil {
		log.Fatal(err)
	}
}

func run(email, password string) error {
	cfg, err := config.LoadEnv()
	if err != nil {
		return err
	}

	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Safe to call even if the server has never run yet — this may be the
	// very first thing someone runs against a fresh database.
	if err := db.Migrate(cfg.DatabaseURL, "migrations"); err != nil {
		return err
	}

	generated := password == ""
	if generated {
		password, err = randomPassword()
		if err != nil {
			return err
		}
	}

	store := adminauth.New(pool, cfg.AdminSessionTTL)
	id, err := store.CreateAdmin(ctx, email, password)
	if err != nil {
		return fmt.Errorf("adminctl: create admin: %w", err)
	}

	fmt.Printf("Admin created: %s (id: %s)\n", email, id)
	if generated {
		fmt.Printf("Generated password (shown once — save it now): %s\n", password)
	}
	return nil
}

// runSeedValues prints the .env lines for the platform HD wallet, in v1's
// format: HD_SEED_PHRASE_ENCRYPTED, and HD_SEED_ENCRYPTION_KEY too when
// none is configured yet (a fresh random key). generate makes a new
// 24-word mnemonic and prints it once, to be written down offline;
// otherwise the mnemonic is read from stdin. Nothing is stored.
func runSeedValues(generate bool) error {
	key, err := configuredSeedKey()
	if err != nil {
		return err
	}
	newKey := key == nil
	if newKey {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return fmt.Errorf("adminctl: generate key: %w", err)
		}
	}

	var mnemonic string
	if generate {
		if mnemonic, err = wallet.GenerateMnemonic(); err != nil {
			return fmt.Errorf("adminctl: generate mnemonic: %w", err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "Paste the mnemonic (one line), then Enter:")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("adminctl: read mnemonic: %w", err)
		}
		mnemonic = line
	}
	encrypted, err := treasury.EncryptHDSeed(mnemonic, key)
	if err != nil {
		return fmt.Errorf("adminctl: %w", err)
	}

	if generate {
		fmt.Printf("Mnemonic (shown once — write it down and store it offline):\n\n  %s\n\n", mnemonic)
		fmt.Println("It is the only way to recover funds at our HD addresses if the .env is lost.")
		fmt.Println()
	}
	fmt.Println("Add to .env:")
	if newKey {
		fmt.Printf("HD_SEED_ENCRYPTION_KEY=%s\n", hex.EncodeToString(key))
	}
	fmt.Printf("HD_SEED_PHRASE_ENCRYPTED=%s\n", encrypted)
	return nil
}

// configuredSeedKey returns HD_SEED_ENCRYPTION_KEY when .env sets one, or
// nil — without requiring the rest of the server config.
func configuredSeedKey() ([]byte, error) {
	cfg, err := config.LoadEnv()
	if err == nil {
		if len(cfg.Treasury.HDWalletSeedEncryptionKey) > 0 {
			return cfg.Treasury.HDWalletSeedEncryptionKey, nil
		}
		return nil, nil
	}
	for _, name := range []string{"HD_SEED_ENCRYPTION_KEY", "HD_WALLET_SEED_ENCRYPTION_KEY"} {
		if v := os.Getenv(name); v != "" {
			key, err := hex.DecodeString(v)
			if err != nil || len(key) != 32 {
				return nil, fmt.Errorf("adminctl: %s must be 32 bytes hex", name)
			}
			return key, nil
		}
	}
	return nil, nil
}

func randomPassword() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("adminctl: generate password: %w", err)
	}
	return hex.EncodeToString(b), nil
}
