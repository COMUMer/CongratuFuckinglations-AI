package controller

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/thanhpk/randstr"
)

type USDTPayRequest struct {
	Amount        int64  `json:"amount"`
	PaymentMethod string `json:"payment_method"`
}

func requestUSDTNetwork(paymentMethod string) (string, bool) {
	switch paymentMethod {
	case model.PaymentMethodUSDTTRC20:
		return service.EpusdtNetworkTron, true
	case model.PaymentMethodUSDTERC20:
		return service.EpusdtNetworkEthereum, true
	default:
		return "", false
	}
}

func requestUSDTMinTopUp() int64 {
	return max(getMinTopup(), int64(operation_setting.GetPaymentSetting().USDTMinTopUp))
}

func requestUSDTTradeNo(userID int) string {
	return fmt.Sprintf("USDT%d%d%s", userID, time.Now().UnixMilli(), randstr.String(4))
}

func isAbsoluteHTTPURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

func requestUSDTCallbackURL() string {
	base := strings.TrimRight(strings.TrimSpace(service.GetCallbackAddress()), "/")
	return base + "/api/usdt/webhook"
}

func requestUSDTPaymentEnabled(network string) bool {
	ps := operation_setting.GetPaymentSetting()
	if !isPaymentComplianceConfirmed() || !ps.USDTEnabled {
		return false
	}
	if network == service.EpusdtNetworkTron {
		return ps.USDTTronEnabled
	}
	if network == service.EpusdtNetworkEthereum {
		return ps.USDTEthereumEnabled
	}
	return false
}

func RequestUSDTPay(c *gin.Context) {
	var req USDTPayRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	network, ok := requestUSDTNetwork(req.PaymentMethod)
	if !ok || !requestUSDTPaymentEnabled(network) {
		paymentError(c, common.NewMessage("Payment method does not exist"))
		return
	}
	if !isUSDTTopUpEnabled() {
		paymentError(c, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}
	ps := operation_setting.GetPaymentSetting()
	client, err := service.NewEpusdtClient(ps.EpusdtBaseURL, ps.EpusdtPID, ps.EpusdtSecret)
	if err != nil {
		paymentError(c, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}
	minTopUp := requestUSDTMinTopUp()
	if req.Amount < minTopUp {
		paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": minTopUp}))
		return
	}

	id := c.GetInt("id")
	if rejectInvalidTopUpQuota(c, id, req.Amount) {
		return
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}
	payMoneyDecimal := decimal.NewFromFloat(getPayMoney(req.Amount, group)).Round(2)
	if payMoneyDecimal.LessThanOrEqual(decimal.NewFromFloat(0.01)) {
		paymentError(c, common.NewMessage("Payment amount is too low"))
		return
	}
	payMoney := payMoneyDecimal.InexactFloat64()

	notifyURL := requestUSDTCallbackURL()
	if !isAbsoluteHTTPURL(notifyURL) {
		paymentError(c, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}
	redirectURL := paymentReturnPath("/wallet?show_history=true")
	if !isAbsoluteHTTPURL(redirectURL) {
		redirectURL = ""
	}

	tradeNo := requestUSDTTradeNo(id)
	topUp := &model.TopUp{
		UserId:          id,
		Amount:          req.Amount,
		Money:           payMoney,
		TradeNo:         tradeNo,
		PaymentMethod:   req.PaymentMethod,
		PaymentProvider: model.PaymentProviderUSDT,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := topUp.Insert(); err != nil {
		logger.LogError(c.Request.Context(), common.LogText("USDT failed to create top-up order user_id=%d trade_no=%s payment_method=%s amount=%d error=%q", id, tradeNo, req.PaymentMethod, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to create order"))
		return
	}

	order, err := client.CreateOrder(c.Request.Context(), service.EpusdtCreateOrderParams{
		OrderID:     tradeNo,
		Amount:      payMoney,
		Network:     network,
		NotifyURL:   notifyURL,
		RedirectURL: redirectURL,
		Name:        fmt.Sprintf("TUC%d", req.Amount),
	})
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("USDT failed to start payment user_id=%d trade_no=%s amount=%d money=%.2f network=%s error=%q", id, tradeNo, req.Amount, payMoney, network, err.Error()))
		var apiErr *service.EpusdtAPIError
		if errors.As(err, &apiErr) && apiErr.HTTPStatus < http.StatusInternalServerError {
			// An explicit rejection cannot have created a gateway order. Ambiguous
			// transport or 5xx failures stay pending so a late paid callback can settle.
			_ = model.UpdatePendingTopUpStatus(tradeNo, model.PaymentProviderUSDT, common.TopUpStatusFailed)
		}
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}

	logger.LogInfo(c.Request.Context(), common.LogText("USDT top-up order created user_id=%d trade_no=%s trade_id=%s amount=%d money=%.2f actual_amount=%.2f network=%s", id, tradeNo, order.TradeID, req.Amount, payMoney, order.ActualAmount, network))
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"payment_url":     order.PaymentURL,
			"order_id":        tradeNo,
			"trade_id":        order.TradeID,
			"actual_amount":   order.ActualAmount,
			"token":           order.Token,
			"network":         order.Network,
			"expiration_time": order.ExpirationTime,
		},
	})
}

func USDTWebhook(c *gin.Context) {
	ctx := c.Request.Context()
	if !isUSDTTopUpEnabled() {
		logger.LogWarn(ctx, common.LogText("USDT webhook rejected reason=webhook_disabled path=%q client_ip=%s", c.Request.RequestURI, c.ClientIP()))
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		logger.LogError(ctx, common.LogText("USDT webhook failed to read request body path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	ps := operation_setting.GetPaymentSetting()
	callback, err := service.VerifyEpusdtCallback(body, ps.EpusdtSecret)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("USDT webhook signature verification failed path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	if strings.TrimSpace(ps.EpusdtPID) != callback.PID {
		logger.LogWarn(ctx, common.LogText("USDT webhook merchant mismatch trade_no=%s callback_pid=%q client_ip=%s", callback.OrderID, callback.PID, c.ClientIP()))
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if callback.Status != 2 {
		logger.LogInfo(ctx, common.LogText("USDT webhook ignored non-paid status trade_no=%s trade_id=%s status=%d client_ip=%s", callback.OrderID, callback.TradeID, callback.Status, c.ClientIP()))
		c.String(http.StatusOK, "ok")
		return
	}

	topUp := model.GetTopUpByTradeNo(callback.OrderID)
	if topUp == nil {
		logger.LogWarn(ctx, common.LogText("USDT webhook order not found trade_no=%s trade_id=%s client_ip=%s", callback.OrderID, callback.TradeID, c.ClientIP()))
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if topUp.PaymentProvider != model.PaymentProviderUSDT {
		logger.LogWarn(ctx, common.LogText("USDT webhook payment provider mismatch trade_no=%s provider=%s client_ip=%s", callback.OrderID, topUp.PaymentProvider, c.ClientIP()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	expectedNetwork, ok := requestUSDTNetwork(topUp.PaymentMethod)
	if !ok {
		logger.LogWarn(ctx, common.LogText("USDT webhook payment method invalid trade_no=%s payment_method=%s client_ip=%s", callback.OrderID, topUp.PaymentMethod, c.ClientIP()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(callback.Token), "USDT") {
		logger.LogWarn(ctx, common.LogText("USDT webhook token mismatch trade_no=%s token=%q client_ip=%s", callback.OrderID, callback.Token, c.ClientIP()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if callback.Network != "" && !strings.EqualFold(strings.TrimSpace(callback.Network), expectedNetwork) {
		logger.LogWarn(ctx, common.LogText("USDT webhook network mismatch trade_no=%s expected=%s callback_network=%q client_ip=%s", callback.OrderID, expectedNetwork, callback.Network, c.ClientIP()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if !decimal.NewFromFloat(topUp.Money).Round(2).Equal(decimal.NewFromFloat(callback.Amount).Round(2)) || callback.ActualAmount <= 0 {
		logger.LogWarn(ctx, common.LogText("USDT webhook amount mismatch trade_no=%s expected=%.2f callback_amount=%.2f actual_amount=%.2f client_ip=%s", callback.OrderID, topUp.Money, callback.Amount, callback.ActualAmount, c.ClientIP()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	alreadyDone, err := model.RechargeUSDT(callback.OrderID, c.ClientIP())
	if err != nil {
		switch {
		case errors.Is(err, model.ErrTopUpNotFound):
			logger.LogWarn(ctx, common.LogText("USDT webhook order not found during settlement trade_no=%s client_ip=%s", callback.OrderID, c.ClientIP()))
			c.AbortWithStatus(http.StatusNotFound)
		case errors.Is(err, model.ErrPaymentMethodMismatch):
			logger.LogWarn(ctx, common.LogText("USDT webhook payment provider mismatch during settlement trade_no=%s client_ip=%s", callback.OrderID, c.ClientIP()))
			c.AbortWithStatus(http.StatusBadRequest)
		case errors.Is(err, model.ErrTopUpStatusInvalid):
			logger.LogWarn(ctx, common.LogText("USDT webhook order status invalid trade_no=%s client_ip=%s", callback.OrderID, c.ClientIP()))
			c.AbortWithStatus(http.StatusConflict)
		default:
			logger.LogError(ctx, common.LogText("USDT webhook settlement failed trade_no=%s client_ip=%s error=%q", callback.OrderID, c.ClientIP(), err.Error()))
			c.AbortWithStatus(http.StatusInternalServerError)
		}
		return
	}
	if alreadyDone {
		logger.LogInfo(ctx, common.LogText("USDT webhook duplicate callback ignored trade_no=%s trade_id=%s network=%s client_ip=%s", callback.OrderID, callback.TradeID, expectedNetwork, c.ClientIP()))
	} else {
		logger.LogInfo(ctx, common.LogText("USDT webhook payment succeeded trade_no=%s trade_id=%s network=%s block_transaction_id=%s client_ip=%s", callback.OrderID, callback.TradeID, expectedNetwork, callback.BlockTransactionID, c.ClientIP()))
	}
	c.String(http.StatusOK, "ok")
}
