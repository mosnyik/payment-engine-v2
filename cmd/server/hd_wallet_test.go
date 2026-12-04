package main

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// A v1-format HD_SEED_PHRASE_ENCRYPTED for the "abandon ... about" test
// mnemonic, under the key 000102...1f.
const testHDSeedEncrypted = "wmnO99+fr2VN515p:ksyXu03QmfMlU/qGtEK60w==:MNLSLWlpPe8u9Ov+UFh4aMBoqdwXaY5mJk0vwM9jyGO0eAuwxz/0a0URuwOs2kY0guoHZE1IbsvG0yNE2PKMv0IYiHFxmj2lAPKUc+4dGJuCuiuU9mbPhK5EF55S"

func TestHDWalletOverHTTP(t *testing.T) {
	cfg := testConfig(t)
	cfg.Treasury.HDWalletSeedEncryptionKey, _ = hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	cfg.Treasury.HDSeedPhraseEncrypted = testHDSeedEncrypted
	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(pool.Close)
	stores, err := buildStores(ctx, cfg, pool)
	if err != nil {
		t.Fatalf("build stores: %v", err)
	}
	router, err := buildRouter(cfg, stores)
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	client := srv.Client()

	adminEmail := "hd-wallet-" + uuid.NewString() + "@sirfi.test"
	if _, err := adminauth.New(pool, cfg.AdminSessionTTL).CreateAdmin(ctx, adminEmail, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("provision admin: %v", err)
	}
	var login struct {
		Token string `json:"token"`
	}
	if resp := doJSON(t, client, http.MethodPost, srv.URL+"/v2/admin/login", "", map[string]string{
		"email": adminEmail, "password": "correct-horse-battery-staple",
	}, &login); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login: %d", resp.StatusCode)
	}

	var platform struct {
		Main map[string]string `json:"main_addresses"`
		Gas  map[string]string `json:"gas_addresses"`
	}
	if resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/admin/hd-wallet", login.Token, nil, &platform); resp.StatusCode != http.StatusOK {
		t.Fatalf("platform wallet: %d", resp.StatusCode)
	}
	seed, _ := wallet.NewSeed("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	defer seed.Close()
	wantMain, _ := wallet.DeriveAddressAtAccount(seed, wallet.Ethereum, 0, 0)
	if platform.Main["ethereum"] != wantMain || len(platform.Main) != 4 || len(platform.Gas) != 4 {
		t.Fatalf("unexpected platform wallet %+v", platform)
	}

	tenantID, err := stores.tenant.CreateTenant(ctx, "HD Parent HTTP "+uuid.NewString())
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	parentURL := srv.URL + "/v2/admin/tenants/" + tenantID.String() + "/hd-parent"
	type parentView struct {
		Source string            `json:"source"`
		Sweep  map[string]string `json:"sweep_addresses"`
	}
	var view parentView
	if resp := doJSON(t, client, http.MethodGet, parentURL, login.Token, nil, &view); resp.StatusCode != http.StatusOK || view.Source != "platform" || view.Sweep["ethereum"] != wantMain {
		t.Fatalf("default parent: %d %+v", resp.StatusCode, view)
	}
	if resp := doJSON(t, client, http.MethodPut, parentURL, login.Token, map[string]string{"mnemonic": "not words"}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mnemonic: expected 400, got %d", resp.StatusCode)
	}

	mnemonic, _ := wallet.GenerateMnemonic()
	body := `{"mnemonic":"` + mnemonic + `"}`
	req, _ := http.NewRequest(http.MethodPut, parentURL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+login.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("set parent: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"tenant_supplied"`) {
		t.Fatalf("set parent: %d %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), strings.Fields(mnemonic)[0]+" ") {
		t.Fatalf("response must never contain the mnemonic: %s", raw)
	}

	if resp := doJSON(t, client, http.MethodDelete, parentURL, login.Token, nil, &view); resp.StatusCode != http.StatusOK || view.Source != "platform" {
		t.Fatalf("clear parent: %d %+v", resp.StatusCode, view)
	}
	if resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/admin/tenants/"+uuid.NewString()+"/hd-parent", login.Token, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown tenant: expected 404, got %d", resp.StatusCode)
	}

	// Without a seed the endpoints say HD is off; a seed that doesn't
	// decrypt stops startup.
	off := testConfig(t)
	offStores, err := buildStores(ctx, off, pool)
	if err != nil {
		t.Fatalf("build stores without seed: %v", err)
	}
	offRouter, _ := buildRouter(off, offStores)
	offSrv := httptest.NewServer(offRouter)
	t.Cleanup(offSrv.Close)
	if resp := doJSON(t, offSrv.Client(), http.MethodGet, offSrv.URL+"/v2/admin/hd-wallet", login.Token, nil, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no seed: expected 503, got %d", resp.StatusCode)
	}
	bad := testConfig(t)
	bad.Treasury.HDWalletSeedEncryptionKey = make([]byte, 32)
	bad.Treasury.HDSeedPhraseEncrypted = testHDSeedEncrypted
	if _, err := buildStores(ctx, bad, pool); err == nil {
		t.Fatalf("expected startup to fail with a wrong HD_SEED_ENCRYPTION_KEY")
	}
}
