package commerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// 商品只带发放物编号和每份数量,商城后台的备注名不往玩家下发;客户端按编号自己拼商品名。
func TestMallSkusCarryGrantIDsInsteadOfNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"skus": []any{
			map[string]any{"skuId": 1, "title": "后台备注", "priceMinor": 600, "currency": "CNY", "available": 9,
				"itemConfigId": 10, "countPerUnit": 2, "currencyType": 0, "currencyAmount": 0},
			map[string]any{"skuId": 1002, "title": "180灵石", "priceMinor": 1800, "currency": "CNY", "available": 5,
				"itemConfigId": 0, "countPerUnit": 0, "currencyType": 1, "currencyAmount": 180},
		}})
	}))
	defer server.Close()
	m, err := NewMall(server.URL, "gateway-only-test-secret-00000000001", "delivery-only-test-secret-0000000002", nil)
	require.NoError(t, err)

	out, err := m.Skus(context.Background(), 42, 0, 10)
	require.NoError(t, err)
	require.Equal(t, uint64(1002), out.GetNextSkuId())
	require.Len(t, out.GetSkus(), 2)

	item := out.GetSkus()[0]
	require.Equal(t, uint32(10), item.GetGrantItemConfigId())
	require.Equal(t, uint32(2), item.GetGrantItemCount())
	require.Zero(t, item.GetGrantCurrencyAmount())

	diamond := out.GetSkus()[1]
	require.Zero(t, diamond.GetGrantItemConfigId())
	require.Equal(t, uint32(1), diamond.GetGrantCurrencyType())
	require.Equal(t, uint64(180), diamond.GetGrantCurrencyAmount())
	require.Equal(t, uint64(1800), diamond.GetPriceMinor())
}
