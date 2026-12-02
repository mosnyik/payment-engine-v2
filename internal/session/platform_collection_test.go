package session_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// platformTestCollection is a collection adapter whose crypto is ours
// (partner-custodied, like Busha): sessions on it settle through the payout
// pipeline. The tests that exercise payouts bind it, since a tenant-provided
// wallet is now settled by the tenant itself (collection_mode "tenant").
type platformTestCollection struct{}

const platformTestCollectionName = "test_platform_collection"

func (platformTestCollection) Name() string                      { return platformTestCollectionName }
func (platformTestCollection) IsEnabled() bool                   { return true }
func (platformTestCollection) CustodyType() treasury.CustodyType { return treasury.CustodyTypePartner }

func (platformTestCollection) ReserveAddress(context.Context, uuid.UUID, string, string) (treasury.ProviderAddress, error) {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return treasury.ProviderAddress{Address: "0x" + hex.EncodeToString(b)}, nil
}
