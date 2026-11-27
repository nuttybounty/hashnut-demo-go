package handler

import (
	"log"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	hashnut "github.com/nuttybounty/hashnut-sdk-go/v4"
	sdkmodel "github.com/nuttybounty/hashnut-sdk-go/v4/model"

	"hashnut-demo-shop/internal/config"
	"hashnut-demo-shop/internal/model"
	"hashnut-demo-shop/internal/store"
)

type Handler struct {
	store  *store.Store
	config *config.HashNutConfig

	// 按 secretKey 缓存 SDK Client
	mu      sync.RWMutex
	clients map[string]*hashnut.Client
}

func New(s *store.Store, cfg *config.HashNutConfig) *Handler {
	return &Handler{
		store:   s,
		config:  cfg,
		clients: make(map[string]*hashnut.Client),
	}
}

func (h *Handler) getClient(secretKey string) *hashnut.Client {
	h.mu.RLock()
	c, ok := h.clients[secretKey]
	h.mu.RUnlock()
	if ok {
		return c
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	// double check
	if c, ok := h.clients[secretKey]; ok {
		return c
	}
	var opts []hashnut.Option
	if h.config.BaseURL != "" {
		opts = append(opts, hashnut.WithBaseURL(h.config.BaseURL))
	}
	c = hashnut.NewClient(secretKey, h.config.TestMode, opts...)
	h.clients[secretKey] = c
	return c
}

// ListProducts GET /api/products
func (h *Handler) ListProducts(c *gin.Context) {
	products, err := h.store.ListProducts()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": products})
}

// ListChains GET /api/chains
func (h *Handler) ListChains(c *gin.Context) {
	chains, err := h.store.ListSupportedChains()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": chains})
}

// ListCheckoutPages GET /api/checkout-pages?blockChain=ETH
//
// 返回该链 API Key 所属商户可用（已启用）的支付页，前端可据此让买家选择支付方式。
// 支付页由 HashNut 按商户需求配置；没有配置时返回空列表，下单不传 checkoutPage 即走 HashNut 默认页。
func (h *Handler) ListCheckoutPages(c *gin.Context) {
	blockChain := c.Query("blockChain")
	if blockChain == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "blockChain is required"})
		return
	}
	apiKey, err := h.store.GetApiKey(blockChain)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported chain: " + blockChain})
		return
	}
	pages, err := h.getClient(apiKey.SecretKey).ListCheckoutPages(&sdkmodel.ListCheckoutPagesRequest{
		AccessKeyID: apiKey.AccessKeyID,
	})
	if err != nil {
		log.Printf("HashNut ListCheckoutPages failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list checkout pages failed: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": pages})
}

// CreateOrder POST /api/orders
// Body: { "productId": 1, "blockChain": "ETH", "tokenSymbol": "usdt",
//         "checkoutPage": "card", "pageParams": {"defaultFiat": "EUR"} }
//
// 使用 v4.1 下单（CreateOrderV41）：
//   - checkoutPage / pageParams 可选；不传 checkoutPage 时走商户默认支付页，再无则走 HashNut 默认页。
//   - checkoutPage 不存在或已停用时 HashNut 直接报错，不会回落到默认页。
//   - 响应一定带 payUrl（指向 HashNut /checkout 页），前端直接跳转。
func (h *Handler) CreateOrder(c *gin.Context) {
	var req struct {
		ProductID    int               `json:"productId" binding:"required"`
		BlockChain   string            `json:"blockChain" binding:"required"`
		TokenSymbol  string            `json:"tokenSymbol" binding:"required"`
		CheckoutPage string            `json:"checkoutPage"`
		PageParams   map[string]string `json:"pageParams"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "productId, blockChain, tokenSymbol are required"})
		return
	}

	product, err := h.store.GetProduct(req.ProductID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
		return
	}

	apiKey, err := h.store.GetApiKey(req.BlockChain)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported chain: " + req.BlockChain})
		return
	}

	sdk := h.getClient(apiKey.SecretKey)
	orderNo := uuid.New().String()

	payOrder, err := sdk.CreateOrderV41(&sdkmodel.CreateOrderRequest{
		AccessKeyID:     apiKey.AccessKeyID,
		MerchantOrderID: orderNo,
		BlockChain:      req.BlockChain,
		TokenSymbol:     req.TokenSymbol,
		Amount:          product.Price,
		SplitterAddress: apiKey.Splitter,
		Subject:         product.Name,
		ExpireDuration:  600,
		CheckoutPage:    req.CheckoutPage,
		PageParams:      req.PageParams,
	})
	if err != nil {
		log.Printf("HashNut CreateOrder failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "create payment order failed: " + err.Error()})
		return
	}

	order := &model.Order{
		OrderNo:        orderNo,
		ProductID:      product.ID,
		Amount:         product.Price,
		BlockChain:     req.BlockChain,
		TokenSymbol:    req.TokenSymbol,
		PayOrderID:     payOrder.PayOrderID,
		AccessSign:     payOrder.AccessSign,
		ReceiptAddress: payOrder.ReceiptAddress,
		PayURL:         payOrder.PayURL,
		Status:         "paying",
	}
	if err := h.store.CreateOrder(order); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "save order failed"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": order})
}

// GetOrder GET /api/orders/:id
func (h *Handler) GetOrder(c *gin.Context) {
	orderNo := c.Param("id")
	order, err := h.store.GetOrder(orderNo)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
		return
	}

	// If still paying, query HashNut for latest status
	if order.Status == "paying" && order.PayOrderID != "" {
		apiKey, err := h.store.GetApiKey(order.BlockChain)
		if err == nil {
			sdk := h.getClient(apiKey.SecretKey)
			payOrder, err := sdk.QueryOrderV41(&sdkmodel.QueryOrderRequest{
				PayOrderID:      order.PayOrderID,
				MerchantOrderID: order.OrderNo,
				AccessSign:      order.AccessSign,
			})
			if err == nil {
				stateInt, _ := payOrder.State.Int64()
				newStatus := mapHashNutState(int(stateInt))
				if newStatus != order.Status {
					_ = h.store.UpdateOrderStatus(order.OrderNo, newStatus, payOrder.PayTxID)
					order.Status = newStatus
					order.PayTxID = payOrder.PayTxID
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"data": order})
}

func mapHashNutState(state int) string {
	switch state {
	case sdkmodel.OrderStateInit, sdkmodel.OrderStatePaid:
		return "paying"
	case sdkmodel.OrderStateConfirming:
		return "confirming"
	case sdkmodel.OrderStateSuccess:
		return "fund received"
	case sdkmodel.OrderStateFinish:
		return "finish"
	case sdkmodel.OrderStateFailed:
		return "failed"
	case sdkmodel.OrderStateExpired:
		return "expired"
	case sdkmodel.OrderStateCanceled:
		return "canceled"
	default:
		return "paying"
	}
}

// ConfirmPaid POST /api/orders/:id/confirm
// Body: { "payTxId": "..." }
func (h *Handler) ConfirmPaid(c *gin.Context) {
	orderNo := c.Param("id")
	var req struct {
		PayTxID string `json:"payTxId" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "payTxId is required"})
		return
	}

	order, err := h.store.GetOrder(orderNo)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
		return
	}

	apiKey, err := h.store.GetApiKey(order.BlockChain)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "chain config not found: " + order.BlockChain})
		return
	}

	sdk := h.getClient(apiKey.SecretKey)
	if err := sdk.ConfirmPaid(&sdkmodel.ConfirmPaidRequest{
		PayOrderID:      order.PayOrderID,
		MerchantOrderID: order.OrderNo,
		AccessSign:      order.AccessSign,
		PayTxID:         req.PayTxID,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "confirm failed: " + err.Error()})
		return
	}

	_ = h.store.UpdateOrderStatus(orderNo, "paying", req.PayTxID)
	c.JSON(http.StatusOK, gin.H{"msg": "ok"})
}
