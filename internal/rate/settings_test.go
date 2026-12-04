package rate_test

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/rate"
)

func TestApplySpread(t *testing.T) {
	cases := []struct{ market, spread, want string }{
		{"1650", "1", "1633.5"},
		{"1650", "0", "1650"},
		{"1425.35", "1.5", "1403.96975"},
		// 996.667000996667: truncated to 6dp, never rounded up.
		{"1000.000001", "0.3333", "996.667"},
		{"1234.567891", "0.0001", "1234.566656"},
	}
	for _, c := range cases {
		got := rate.ApplySpread(decimal.RequireFromString(c.market), decimal.RequireFromString(c.spread))
		if !got.Equal(decimal.RequireFromString(c.want)) {
			t.Errorf("ApplySpread(%s, %s%%) = %s, want %s", c.market, c.spread, got, c.want)
		}
	}
}
