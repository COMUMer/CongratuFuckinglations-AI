package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

const (
	usdtTestPID    = "1000"
	usdtTestSecret = "test-epusdt-secret"
)

func setupUSDTControllerTest(t *testing.T, gatewayURL string) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	confirmPaymentComplianceForTest(t)

	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldIsMaster, oldRedis, oldMemory := common.IsMasterNode, common.RedisEnabled, common.MemoryCacheEnabled
	oldQuotaPerUnit := common.QuotaPerUnit
	oldPrice, oldMinTopUp := operation_setting.Price, operation_setting.MinTopUp
	oldDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	oldCustomCallbackAddress := operation_setting.CustomCallbackAddress
	oldServerAddress := system_setting.ServerAddress
	paymentSetting := operation_setting.GetPaymentSetting()
	oldPaymentSetting := *paymentSetting

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}, &model.Log{}))

	model.DB, model.LOG_DB = db, db
	common.IsMasterNode = true
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.QuotaPerUnit = 500000
	operation_setting.Price = 7.3
	operation_setting.MinTopUp = 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	operation_setting.CustomCallbackAddress = ""
	system_setting.ServerAddress = "https://dashboard.example.com"
	paymentSetting.USDTEnabled = true
	paymentSetting.EpusdtBaseURL = gatewayURL
	paymentSetting.EpusdtPID = usdtTestPID
	paymentSetting.EpusdtSecret = usdtTestSecret
	paymentSetting.USDTTronEnabled = true
	paymentSetting.USDTEthereumEnabled = true
	paymentSetting.USDTMinTopUp = 1

	t.Cleanup(func() {
		*paymentSetting = oldPaymentSetting
		operation_setting.Price = oldPrice
		operation_setting.MinTopUp = oldMinTopUp
		operation_setting.GetGeneralSetting().QuotaDisplayType = oldDisplayType
		operation_setting.CustomCallbackAddress = oldCustomCallbackAddress
		system_setting.ServerAddress = oldServerAddress
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMainType, oldLogType)
		common.IsMasterNode = oldIsMaster
		common.RedisEnabled = oldRedis
		common.MemoryCacheEnabled = oldMemory
		common.QuotaPerUnit = oldQuotaPerUnit
	})
	return db
}

func createUSDTTestUser(t *testing.T, id int) *model.User {
	t.Helper()
	user := &model.User{
		Id:       id,
		Username: fmt.Sprintf("usdt_user_%d", id),
		Status:   common.UserStatusEnabled,
		Quota:    0,
	}
	require.NoError(t, model.DB.Create(user).Error)
	return user
}

func postUSDTRequest(t *testing.T, handler gin.HandlerFunc, path string, body string, userID int) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if userID != 0 {
		c.Set("id", userID)
	}
	require.NotPanics(t, func() { handler(c) })
	return recorder
}

func epusdtTestSign(payload map[string]any, secret string) string {
	keys := make([]string, 0, len(payload))
	values := make(map[string]string, len(payload))
	for key, value := range payload {
		if key == "signature" {
			continue
		}
		var serialized string
		switch v := value.(type) {
		case string:
			serialized = v
		case float64:
			serialized = strconv.FormatFloat(v, 'f', -1, 64)
		case int:
			serialized = strconv.Itoa(v)
		case int64:
			serialized = strconv.FormatInt(v, 10)
		default:
			continue
		}
		if serialized == "" {
			continue
		}
		keys = append(keys, key)
		values[key] = serialized
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+values[key])
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join(parts, "&")))
	return hex.EncodeToString(mac.Sum(nil))
}

type usdtMockGateway struct {
	server *httptest.Server
	mu     sync.Mutex
	method string
	path   string
	body   []byte
	fields map[string]any
}

func newUSDTMockGateway(t *testing.T, fail bool) *usdtMockGateway {
	t.Helper()
	gateway := &usdtMockGateway{}
	gateway.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		var fields map[string]any
		if err := common.Unmarshal(body, &fields); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		gateway.mu.Lock()
		gateway.method = r.Method
		gateway.path = r.URL.Path
		gateway.body = body
		gateway.fields = fields
		gateway.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if fail {
			_, _ = w.Write([]byte(`{"status_code":400,"message":"invalid merchant","data":null}`))
			return
		}
		orderID, _ := fields["order_id"].(string)
		network, _ := fields["network"].(string)
		result := map[string]any{
			"status_code": 200,
			"message":     "success",
			"data": map[string]any{
				"trade_id":        "gw-trade-" + orderID,
				"order_id":        orderID,
				"amount":          73,
				"currency":        "cny",
				"actual_amount":   9.86,
				"token":           "usdt",
				"network":         network,
				"status":          1,
				"expiration_time": 1790000000,
				"payment_url":     "https://pay.example.com/pay/checkout-counter/" + orderID,
			},
		}
		encoded, err := common.Marshal(result)
		if err != nil {
			http.Error(w, "encode failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(gateway.server.Close)
	return gateway
}

func (g *usdtMockGateway) snapshot() (method string, path string, fields map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.method, g.path, maps.Clone(g.fields)
}

func TestVerifyEpusdtCallbackMatchesOfficialSignatureVector(t *testing.T) {
	raw := []byte(`{"pid":"1000","trade_id":"20260523171652123456001","order_id":"USDT-test-001","amount":73,"actual_amount":10.5,"receive_address":"TTestTronAddress001","token":"USDT","block_transaction_id":"tx-hash-001","status":2,"signature":"0229c8575c576f9b02d65422da67643db739db14ecf06253c7dc239c1daa6935"}`)
	callback, err := service.VerifyEpusdtCallback(raw, "test-epusdt-secret")
	require.NoError(t, err)
	assert.Equal(t, "USDT-test-001", callback.OrderID)
	assert.Equal(t, 73.0, callback.Amount)
	assert.Equal(t, 10.5, callback.ActualAmount)
	assert.Equal(t, 2, callback.Status)

	tampered := []byte(strings.Replace(string(raw), `"amount":73`, `"amount":74`, 1))
	_, err = service.VerifyEpusdtCallback(tampered, "test-epusdt-secret")
	assert.ErrorIs(t, err, service.ErrEpusdtInvalidSignature)
}

func decodeUSDTPayResponse(t *testing.T, recorder *httptest.ResponseRecorder) (string, string, string, map[string]any) {
	t.Helper()
	var envelope struct {
		Message    string `json:"message"`
		Data       any    `json:"data"`
		MessageKey string `json:"message_key"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &envelope))
	if envelope.Data == nil {
		return envelope.Message, envelope.MessageKey, "", nil
	}
	text, isString := envelope.Data.(string)
	if isString {
		return envelope.Message, envelope.MessageKey, text, nil
	}
	data, ok := envelope.Data.(map[string]any)
	require.True(t, ok)
	return envelope.Message, envelope.MessageKey, "", data
}

func TestRequestUSDTPayCreatesOrderForBothNetworks(t *testing.T) {
	testCases := []struct {
		name          string
		paymentMethod string
		network       string
	}{
		{name: "trc20", paymentMethod: model.PaymentMethodUSDTTRC20, network: service.EpusdtNetworkTron},
		{name: "erc20", paymentMethod: model.PaymentMethodUSDTERC20, network: service.EpusdtNetworkEthereum},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := newUSDTMockGateway(t, false)
			setupUSDTControllerTest(t, gateway.server.URL)
			user := createUSDTTestUser(t, 100)

			recorder := postUSDTRequest(t, RequestUSDTPay, "/api/user/usdt/pay",
				fmt.Sprintf(`{"amount":10,"payment_method":%q}`, tc.paymentMethod), user.Id)
			assert.Equal(t, http.StatusOK, recorder.Code)
			message, _, dataText, data := decodeUSDTPayResponse(t, recorder)
			require.Equal(t, "success", message)
			assert.Empty(t, dataText)
			require.NotNil(t, data)
			orderID, ok := data["order_id"].(string)
			require.True(t, ok)
			assert.NotEmpty(t, orderID)
			assert.LessOrEqual(t, len(orderID), 32)
			assert.Equal(t, "https://pay.example.com/pay/checkout-counter/"+orderID, data["payment_url"])
			assert.Equal(t, float64(9.86), data["actual_amount"])
			assert.Equal(t, tc.network, data["network"])
			assert.Equal(t, "usdt", data["token"])

			method, path, fields := gateway.snapshot()
			assert.Equal(t, http.MethodPost, method)
			assert.Equal(t, "/payments/gmpay/v1/order/create-transaction", path)
			require.NotNil(t, fields)
			assert.Equal(t, usdtTestPID, fields["pid"])
			assert.Equal(t, orderID, fields["order_id"])
			assert.Equal(t, "cny", fields["currency"])
			assert.Equal(t, float64(73), fields["amount"])
			assert.Equal(t, "usdt", fields["token"])
			assert.Equal(t, tc.network, fields["network"])
			assert.Equal(t, "https://dashboard.example.com/api/usdt/webhook", fields["notify_url"])
			assert.Equal(t, "https://dashboard.example.com/wallet?show_history=true", fields["redirect_url"])
			assert.Equal(t, "TUC10", fields["name"])
			signature, _ := fields["signature"].(string)
			assert.Equal(t, epusdtTestSign(fields, usdtTestSecret), signature)

			topUp := model.GetTopUpByTradeNo(orderID)
			require.NotNil(t, topUp)
			assert.Equal(t, user.Id, topUp.UserId)
			assert.Equal(t, int64(10), topUp.Amount)
			assert.Equal(t, 73.0, topUp.Money)
			assert.Equal(t, tc.paymentMethod, topUp.PaymentMethod)
			assert.Equal(t, model.PaymentProviderUSDT, topUp.PaymentProvider)
			assert.Equal(t, common.TopUpStatusPending, topUp.Status)
		})
	}
}

func TestRequestUSDTPayRejectsDisabledNetworkAndFailedGateway(t *testing.T) {
	t.Run("disabled network", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, false)
		setupUSDTControllerTest(t, gateway.server.URL)
		operation_setting.GetPaymentSetting().USDTEthereumEnabled = false
		user := createUSDTTestUser(t, 101)

		recorder := postUSDTRequest(t, RequestUSDTPay, "/api/user/usdt/pay",
			`{"amount":10,"payment_method":"usdt_erc20"}`, user.Id)
		message, _, dataText, _ := decodeUSDTPayResponse(t, recorder)
		assert.Equal(t, "error", message)
		assert.Equal(t, "Payment method does not exist", dataText)
		method, _, _ := gateway.snapshot()
		assert.Empty(t, method)
		var count int64
		require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
		assert.Zero(t, count)
	})

	t.Run("below minimum", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, false)
		setupUSDTControllerTest(t, gateway.server.URL)
		operation_setting.GetPaymentSetting().USDTMinTopUp = 5
		user := createUSDTTestUser(t, 102)

		recorder := postUSDTRequest(t, RequestUSDTPay, "/api/user/usdt/pay",
			`{"amount":2,"payment_method":"usdt_trc20"}`, user.Id)
		message, messageKey, _, _ := decodeUSDTPayResponse(t, recorder)
		assert.Equal(t, "error", message)
		assert.Equal(t, "Top-up amount cannot be less than {{min}}", messageKey)
		method, _, _ := gateway.snapshot()
		assert.Empty(t, method)
	})

	t.Run("gateway failure marks order failed", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, true)
		setupUSDTControllerTest(t, gateway.server.URL)
		user := createUSDTTestUser(t, 103)

		recorder := postUSDTRequest(t, RequestUSDTPay, "/api/user/usdt/pay",
			`{"amount":10,"payment_method":"usdt_trc20"}`, user.Id)
		message, _, dataText, _ := decodeUSDTPayResponse(t, recorder)
		assert.Equal(t, "error", message)
		assert.Equal(t, "Failed to start payment", dataText)
		var topUp model.TopUp
		require.NoError(t, model.DB.Where("user_id = ?", user.Id).First(&topUp).Error)
		assert.Equal(t, common.TopUpStatusFailed, topUp.Status)
	})
}

func createUSDTTestOrder(t *testing.T, userID int, tradeNo string, method string, provider string) {
	t.Helper()
	order := &model.TopUp{
		UserId:          userID,
		Amount:          2,
		Money:           14.6,
		TradeNo:         tradeNo,
		PaymentMethod:   method,
		PaymentProvider: provider,
		CreateTime:      100,
		Status:          common.TopUpStatusPending,
	}
	require.NoError(t, model.DB.Create(order).Error)
}

func signedUSDTWebhook(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	signed := maps.Clone(payload)
	signed["signature"] = epusdtTestSign(payload, usdtTestSecret)
	body, err := common.Marshal(signed)
	require.NoError(t, err)
	return body
}

func usdtWebhookPayload(orderID string, amount float64, status int) map[string]any {
	return map[string]any{
		"pid":                  usdtTestPID,
		"trade_id":             "gw-trade-" + orderID,
		"order_id":             orderID,
		"amount":               amount,
		"actual_amount":        2.0,
		"receive_address":      "TTestTronAddress001",
		"token":                "USDT",
		"block_transaction_id": "tx-hash-001",
		"status":               status,
	}
}

func postUSDTWebhook(t *testing.T, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/usdt/webhook", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	require.NotPanics(t, func() { USDTWebhook(c) })
	return recorder
}

func userQuotaForUSDTTest(t *testing.T, userID int) int {
	t.Helper()
	var user model.User
	require.NoError(t, model.DB.Select("quota").Where("id = ?", userID).First(&user).Error)
	return user.Quota
}

func topUpStatusForUSDTTest(t *testing.T, tradeNo string) string {
	t.Helper()
	topUp := model.GetTopUpByTradeNo(tradeNo)
	require.NotNil(t, topUp)
	return topUp.Status
}

func TestUSDTWebhookSettlesValidCallbackIdempotently(t *testing.T) {
	gateway := newUSDTMockGateway(t, false)
	setupUSDTControllerTest(t, gateway.server.URL)
	user := createUSDTTestUser(t, 110)
	createUSDTTestOrder(t, user.Id, "USDT-WEBHOOK-OK", model.PaymentMethodUSDTTRC20, model.PaymentProviderUSDT)
	payload := usdtWebhookPayload("USDT-WEBHOOK-OK", 14.6, 2)

	first := postUSDTWebhook(t, signedUSDTWebhook(t, payload))
	assert.Equal(t, http.StatusOK, first.Code)
	assert.Equal(t, "ok", first.Body.String())
	assert.Equal(t, 2*500000, userQuotaForUSDTTest(t, user.Id))
	assert.Equal(t, common.TopUpStatusSuccess, topUpStatusForUSDTTest(t, "USDT-WEBHOOK-OK"))
	order := model.GetTopUpByTradeNo("USDT-WEBHOOK-OK")
	require.NotNil(t, order)
	assert.NotZero(t, order.CompleteTime)

	second := postUSDTWebhook(t, signedUSDTWebhook(t, payload))
	assert.Equal(t, http.StatusOK, second.Code)
	assert.Equal(t, "ok", second.Body.String())
	assert.Equal(t, 2*500000, userQuotaForUSDTTest(t, user.Id))
}

func TestUSDTWebhookRejectsInvalidSignedCallbacks(t *testing.T) {
	testCases := []struct {
		name     string
		mutate   func(payload map[string]any)
		wantCode int
	}{
		{
			name:     "tampered signature",
			wantCode: http.StatusUnauthorized,
		},
		{
			name: "signed amount mismatch",
			mutate: func(payload map[string]any) {
				payload["amount"] = 14.61
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "network mismatch",
			mutate: func(payload map[string]any) {
				payload["network"] = service.EpusdtNetworkEthereum
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "token mismatch",
			mutate: func(payload map[string]any) {
				payload["token"] = "USDC"
			},
			wantCode: http.StatusBadRequest,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := newUSDTMockGateway(t, false)
			setupUSDTControllerTest(t, gateway.server.URL)
			user := createUSDTTestUser(t, 120)
			tradeNo := "USDT-WEBHOOK-" + strings.ReplaceAll(tc.name, " ", "-")
			createUSDTTestOrder(t, user.Id, tradeNo, model.PaymentMethodUSDTTRC20, model.PaymentProviderUSDT)
			payload := usdtWebhookPayload(tradeNo, 14.6, 2)
			if tc.name == "tampered signature" {
				body := signedUSDTWebhook(t, payload)
				body = []byte(strings.Replace(string(body), `"amount":14.6`, `"amount":14.61`, 1))
				recorder := postUSDTWebhook(t, body)
				assert.Equal(t, tc.wantCode, recorder.Code)
			} else {
				if tc.mutate != nil {
					tc.mutate(payload)
				}
				recorder := postUSDTWebhook(t, signedUSDTWebhook(t, payload))
				assert.Equal(t, tc.wantCode, recorder.Code)
			}
			assert.Zero(t, userQuotaForUSDTTest(t, user.Id))
			assert.Equal(t, common.TopUpStatusPending, topUpStatusForUSDTTest(t, tradeNo))
		})
	}
}

func TestUSDTWebhookRejectsForeignProviderAndUnknownOrders(t *testing.T) {
	t.Run("foreign provider", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, false)
		setupUSDTControllerTest(t, gateway.server.URL)
		user := createUSDTTestUser(t, 130)
		createUSDTTestOrder(t, user.Id, "USDT-WEBHOOK-FOREIGN", model.PaymentMethodUSDTTRC20, model.PaymentProviderStripe)
		recorder := postUSDTWebhook(t, signedUSDTWebhook(t, usdtWebhookPayload("USDT-WEBHOOK-FOREIGN", 14.6, 2)))
		assert.Equal(t, http.StatusBadRequest, recorder.Code)
		assert.Zero(t, userQuotaForUSDTTest(t, user.Id))
		assert.Equal(t, common.TopUpStatusPending, topUpStatusForUSDTTest(t, "USDT-WEBHOOK-FOREIGN"))
	})

	t.Run("unknown order", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, false)
		setupUSDTControllerTest(t, gateway.server.URL)
		recorder := postUSDTWebhook(t, signedUSDTWebhook(t, usdtWebhookPayload("USDT-WEBHOOK-UNKNOWN", 14.6, 2)))
		assert.Equal(t, http.StatusNotFound, recorder.Code)
	})

	t.Run("non-paid status is not credited", func(t *testing.T) {
		gateway := newUSDTMockGateway(t, false)
		setupUSDTControllerTest(t, gateway.server.URL)
		user := createUSDTTestUser(t, 131)
		createUSDTTestOrder(t, user.Id, "USDT-WEBHOOK-PENDING", model.PaymentMethodUSDTTRC20, model.PaymentProviderUSDT)
		recorder := postUSDTWebhook(t, signedUSDTWebhook(t, usdtWebhookPayload("USDT-WEBHOOK-PENDING", 14.6, 1)))
		assert.Equal(t, http.StatusOK, recorder.Code)
		assert.Equal(t, "ok", recorder.Body.String())
		assert.Zero(t, userQuotaForUSDTTest(t, user.Id))
		assert.Equal(t, common.TopUpStatusPending, topUpStatusForUSDTTest(t, "USDT-WEBHOOK-PENDING"))
	})
}

func TestGetTopUpInfoIncludesEnabledUSDTMethods(t *testing.T) {
	gateway := newUSDTMockGateway(t, false)
	setupUSDTControllerTest(t, gateway.server.URL)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/user/topup/info", nil)
	require.NotPanics(t, func() { GetTopUpInfo(c) })

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			EnableUSDT bool             `json:"enable_usdt_topup"`
			USDTMinTop int64            `json:"usdt_min_topup"`
			PayMethods []map[string]any `json:"pay_methods"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.True(t, response.Data.EnableUSDT)
	assert.Equal(t, int64(1), response.Data.USDTMinTop)
	types := make(map[string]bool, len(response.Data.PayMethods))
	for _, method := range response.Data.PayMethods {
		methodType, _ := method["type"].(string)
		types[methodType] = true
	}
	assert.True(t, types[model.PaymentMethodUSDTTRC20])
	assert.True(t, types[model.PaymentMethodUSDTERC20])
}

func TestRechargeUSDTRejectsForeignProviderAndNonPendingOrders(t *testing.T) {
	gateway := newUSDTMockGateway(t, false)
	setupUSDTControllerTest(t, gateway.server.URL)
	user := createUSDTTestUser(t, 140)

	createUSDTTestOrder(t, user.Id, "USDT-GUARD-FOREIGN", model.PaymentMethodUSDTTRC20, model.PaymentProviderStripe)
	_, err := model.RechargeUSDT("USDT-GUARD-FOREIGN", "127.0.0.1")
	assert.ErrorIs(t, err, model.ErrPaymentMethodMismatch)
	assert.Equal(t, common.TopUpStatusPending, topUpStatusForUSDTTest(t, "USDT-GUARD-FOREIGN"))

	createUSDTTestOrder(t, user.Id, "USDT-GUARD-METHOD", "alipay", model.PaymentProviderUSDT)
	_, err = model.RechargeUSDT("USDT-GUARD-METHOD", "127.0.0.1")
	assert.ErrorIs(t, err, model.ErrPaymentMethodMismatch)

	expired := &model.TopUp{
		UserId: user.Id, Amount: 2, Money: 14.6, TradeNo: "USDT-GUARD-EXPIRED",
		PaymentMethod: model.PaymentMethodUSDTTRC20, PaymentProvider: model.PaymentProviderUSDT,
		Status: common.TopUpStatusExpired,
	}
	require.NoError(t, model.DB.Create(expired).Error)
	_, err = model.RechargeUSDT("USDT-GUARD-EXPIRED", "127.0.0.1")
	assert.ErrorIs(t, err, model.ErrTopUpStatusInvalid)

	_, err = model.RechargeUSDT("USDT-GUARD-MISSING", "127.0.0.1")
	assert.ErrorIs(t, err, model.ErrTopUpNotFound)
	assert.Zero(t, userQuotaForUSDTTest(t, user.Id))
}

func TestRechargeUSDTDatabaseMatrix(t *testing.T) {
	dialects := []struct {
		kind common.DatabaseType
		env  string
	}{
		{kind: common.DatabaseTypeSQLite},
		{kind: common.DatabaseTypeMySQL, env: "TEST_MYSQL_DSN"},
		{kind: common.DatabaseTypePostgreSQL, env: "TEST_POSTGRES_DSN"},
	}
	for _, dialect := range dialects {
		t.Run(string(dialect.kind), func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect.kind {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(":memory:")
			case common.DatabaseTypeMySQL:
				dsn := strings.TrimSpace(os.Getenv(dialect.env))
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case common.DatabaseTypePostgreSQL:
				dsn := strings.TrimSpace(os.Getenv(dialect.env))
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			prefix := "ut_" + string(dialect.kind) + "_"
			db, err := gorm.Open(driver, &gorm.Config{
				NamingStrategy: schema.NamingStrategy{TablePrefix: prefix},
			})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)

			oldDB, oldLogDB := model.DB, model.LOG_DB
			oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			oldIsMaster, oldRedis, oldMemory := common.IsMasterNode, common.RedisEnabled, common.MemoryCacheEnabled
			oldQuotaPerUnit := common.QuotaPerUnit
			t.Cleanup(func() {
				_ = db.Migrator().DropTable(&model.User{}, &model.TopUp{}, &model.Log{})
				model.DB, model.LOG_DB = oldDB, oldLogDB
				common.SetDatabaseTypes(oldMainType, oldLogType)
				common.IsMasterNode = oldIsMaster
				common.RedisEnabled = oldRedis
				common.MemoryCacheEnabled = oldMemory
				common.QuotaPerUnit = oldQuotaPerUnit
				_ = sqlDB.Close()
			})
			model.DB, model.LOG_DB = db, db
			common.SetDatabaseTypes(dialect.kind, dialect.kind)
			common.IsMasterNode = true
			common.RedisEnabled = false
			common.MemoryCacheEnabled = false
			common.QuotaPerUnit = 500000
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.Log{}))

			user := &model.User{Id: 9001, Username: "usdt_matrix_user", Status: common.UserStatusEnabled, Quota: 0}
			require.NoError(t, db.Create(user).Error)
			order := &model.TopUp{
				UserId: user.Id, Amount: 2, Money: 14.6, TradeNo: "USDT-MATRIX-" + string(dialect.kind),
				PaymentMethod: model.PaymentMethodUSDTERC20, PaymentProvider: model.PaymentProviderUSDT,
				Status: common.TopUpStatusPending, CreateTime: 100,
			}
			require.NoError(t, db.Create(order).Error)

			alreadyDone, err := model.RechargeUSDT(order.TradeNo, "127.0.0.1")
			require.NoError(t, err)
			assert.False(t, alreadyDone)
			var storedUser model.User
			require.NoError(t, db.Where("id = ?", user.Id).First(&storedUser).Error)
			assert.Equal(t, 2*500000, storedUser.Quota)
			var storedOrder model.TopUp
			require.NoError(t, db.Where("trade_no = ?", order.TradeNo).First(&storedOrder).Error)
			assert.Equal(t, common.TopUpStatusSuccess, storedOrder.Status)
			assert.NotZero(t, storedOrder.CompleteTime)

			alreadyDone, err = model.RechargeUSDT(order.TradeNo, "127.0.0.1")
			require.NoError(t, err)
			assert.True(t, alreadyDone)
			require.NoError(t, db.Where("id = ?", user.Id).First(&storedUser).Error)
			assert.Equal(t, 2*500000, storedUser.Quota)
		})
	}
}
