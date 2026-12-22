package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
)

const (
	EpusdtTokenUSDT       = "usdt"
	EpusdtNetworkTron     = "tron"
	EpusdtNetworkEthereum = "ethereum"

	epusdtCreateOrderPath  = "/payments/gmpay/v1/order/create-transaction"
	epusdtMaxResponseBytes = 1 << 20
)

var ErrEpusdtInvalidSignature = errors.New("invalid epusdt callback signature")

type EpusdtAPIError struct {
	HTTPStatus int
	StatusCode int
	Message    string
}

func (e *EpusdtAPIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("epusdt API error (http=%d, code=%d): %s", e.HTTPStatus, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("epusdt API error (http=%d, code=%d)", e.HTTPStatus, e.StatusCode)
}

type EpusdtClient struct {
	baseURL    string
	pid        string
	secret     string
	httpClient *http.Client
}

type EpusdtCreateOrderParams struct {
	OrderID     string
	Amount      float64
	Network     string
	NotifyURL   string
	RedirectURL string
	Name        string
}

type EpusdtOrder struct {
	TradeID        string
	OrderID        string
	Amount         float64
	Currency       string
	ActualAmount   float64
	Token          string
	Network        string
	Status         int
	ExpirationTime int64
	PaymentURL     string
}

type EpusdtCallback struct {
	PID                string
	TradeID            string
	OrderID            string
	Amount             float64
	ActualAmount       float64
	ReceiveAddress     string
	Token              string
	Network            string
	BlockTransactionID string
	Status             int
}

func NewEpusdtClient(baseURL string, pid string, secret string) (*EpusdtClient, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	pid = strings.TrimSpace(pid)
	secret = strings.TrimSpace(secret)
	if baseURL == "" || pid == "" || secret == "" {
		return nil, errors.New("epusdt configuration is incomplete")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("epusdt base URL must be an http(s) URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("epusdt base URL must not contain query or fragment")
	}
	return &EpusdtClient{
		baseURL:    baseURL,
		pid:        pid,
		secret:     secret,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}, nil
}

func (c *EpusdtClient) CreateOrder(ctx context.Context, params EpusdtCreateOrderParams) (*EpusdtOrder, error) {
	orderID := strings.TrimSpace(params.OrderID)
	if orderID == "" {
		return nil, errors.New("epusdt order id is required")
	}
	network := strings.ToLower(strings.TrimSpace(params.Network))
	if network != EpusdtNetworkTron && network != EpusdtNetworkEthereum {
		return nil, errors.New("unsupported epusdt network")
	}
	amount := decimal.NewFromFloat(params.Amount).Round(2)
	if amount.LessThanOrEqual(decimal.NewFromFloat(0.01)) {
		return nil, errors.New("epusdt amount must be greater than 0.01")
	}
	notifyURL := strings.TrimSpace(params.NotifyURL)
	if !isHTTPURL(notifyURL) {
		return nil, errors.New("epusdt notify URL must be an http(s) URL")
	}
	redirectURL := strings.TrimSpace(params.RedirectURL)
	if redirectURL != "" && !isHTTPURL(redirectURL) {
		return nil, errors.New("epusdt redirect URL must be an http(s) URL")
	}

	amountValue := amount.InexactFloat64()
	payload := map[string]any{
		"pid":        c.pid,
		"order_id":   orderID,
		"currency":   "cny",
		"amount":     amountValue,
		"token":      EpusdtTokenUSDT,
		"network":    network,
		"notify_url": notifyURL,
	}
	if redirectURL != "" {
		payload["redirect_url"] = redirectURL
	}
	if name := strings.TrimSpace(params.Name); name != "" {
		payload["name"] = name
	}
	signature := epusdtSignature(payload, c.secret)
	bodyPayload := make(map[string]any, len(payload)+1)
	maps.Copy(bodyPayload, payload)
	bodyPayload["signature"] = signature
	body, err := common.Marshal(bodyPayload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+epusdtCreateOrderPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, epusdtMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(responseBody) > epusdtMaxResponseBytes {
		return nil, errors.New("epusdt response is too large")
	}

	var envelope struct {
		StatusCode int    `json:"status_code"`
		Message    string `json:"message"`
		RequestID  string `json:"request_id"`
		Data       struct {
			TradeID        string  `json:"trade_id"`
			OrderID        string  `json:"order_id"`
			Amount         float64 `json:"amount"`
			Currency       string  `json:"currency"`
			ActualAmount   float64 `json:"actual_amount"`
			Token          string  `json:"token"`
			Network        string  `json:"network"`
			Status         int     `json:"status"`
			ExpirationTime int64   `json:"expiration_time"`
			PaymentURL     string  `json:"payment_url"`
		} `json:"data"`
	}
	if err := common.Unmarshal(responseBody, &envelope); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &EpusdtAPIError{HTTPStatus: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || envelope.StatusCode != 200 {
		return nil, &EpusdtAPIError{HTTPStatus: resp.StatusCode, StatusCode: envelope.StatusCode, Message: envelope.Message}
	}
	if envelope.Data.TradeID == "" {
		return nil, errors.New("epusdt response missing trade_id")
	}
	if envelope.Data.OrderID != "" && envelope.Data.OrderID != orderID {
		return nil, errors.New("epusdt response order_id mismatch")
	}
	if envelope.Data.Network == "" {
		envelope.Data.Network = network
	}
	if envelope.Data.Token == "" {
		envelope.Data.Token = EpusdtTokenUSDT
	}
	paymentURL := strings.TrimSpace(envelope.Data.PaymentURL)
	if paymentURL == "" {
		paymentURL = c.baseURL + "/pay/checkout-counter/" + url.PathEscape(envelope.Data.TradeID)
	}
	if !isHTTPURL(paymentURL) {
		return nil, errors.New("epusdt response payment_url must be an http(s) URL")
	}
	return &EpusdtOrder{
		TradeID:        envelope.Data.TradeID,
		OrderID:        orderID,
		Amount:         envelope.Data.Amount,
		Currency:       envelope.Data.Currency,
		ActualAmount:   envelope.Data.ActualAmount,
		Token:          envelope.Data.Token,
		Network:        envelope.Data.Network,
		Status:         envelope.Data.Status,
		ExpirationTime: envelope.Data.ExpirationTime,
		PaymentURL:     paymentURL,
	}, nil
}

func VerifyEpusdtCallback(raw []byte, secret string) (*EpusdtCallback, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errors.New("epusdt callback secret is not configured")
	}
	var params map[string]any
	if err := common.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	signature, _ := params["signature"].(string)
	signature = strings.ToLower(strings.TrimSpace(signature))
	if signature == "" {
		return nil, ErrEpusdtInvalidSignature
	}
	expected := epusdtSignature(params, secret)
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return nil, ErrEpusdtInvalidSignature
	}
	callback := &EpusdtCallback{
		PID:                epusdtString(params, "pid"),
		TradeID:            epusdtString(params, "trade_id"),
		OrderID:            epusdtString(params, "order_id"),
		Amount:             epusdtFloat(params, "amount"),
		ActualAmount:       epusdtFloat(params, "actual_amount"),
		ReceiveAddress:     epusdtString(params, "receive_address"),
		Token:              epusdtString(params, "token"),
		Network:            epusdtString(params, "network"),
		BlockTransactionID: epusdtString(params, "block_transaction_id"),
		Status:             int(epusdtFloat(params, "status")),
	}
	if callback.OrderID == "" || callback.Status == 0 {
		return nil, errors.New("epusdt callback missing required fields")
	}
	return callback, nil
}

func epusdtSignature(params map[string]any, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(epusdtSigningString(params)))
	return hex.EncodeToString(mac.Sum(nil))
}

func epusdtSigningString(params map[string]any) string {
	keys := make([]string, 0, len(params))
	values := make(map[string]string, len(params))
	for key, value := range params {
		if key == "signature" {
			continue
		}
		serialized, ok := epusdtSignatureValue(value)
		if !ok || serialized == "" {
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
	return strings.Join(parts, "&")
}

func epusdtSignatureValue(value any) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "", false
	case string:
		return v, v != ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case bool:
		return "", false
	default:
		return "", false
	}
}

func epusdtString(params map[string]any, key string) string {
	value, _ := params[key].(string)
	return strings.TrimSpace(value)
}

func epusdtFloat(params map[string]any, key string) float64 {
	switch value := params[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err == nil {
			return parsed
		}
	}
	return 0
}

func isHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https")
}
