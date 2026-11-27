package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"

	hashnut "github.com/nuttybounty/hashnut-sdk-go/v4"
	sdkmodel "github.com/nuttybounty/hashnut-sdk-go/v4/model"

	"hashnut-demo-shop/internal/config"
	"hashnut-demo-shop/internal/store"
)

type NotifyHandler struct {
	store   *store.Store
	config  *config.HashNutConfig
	mu      sync.RWMutex
	clients map[string]*hashnut.Client
}

func New(s *store.Store, cfg *config.HashNutConfig) *NotifyHandler {
	return &NotifyHandler{
		store:   s,
		config:  cfg,
		clients: make(map[string]*hashnut.Client),
	}
}

func (h *NotifyHandler) getClient(secretKey string) *hashnut.Client {
	h.mu.RLock()
	c, ok := h.clients[secretKey]
	h.mu.RUnlock()
	if ok {
		return c
	}

	h.mu.Lock()
	defer h.mu.Unlock()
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

// HandleNotify POST /api/notify
//
// HashNut 支付结果通知的推荐处理方式：
//
//  1. 读取原始请求体（验签用的必须是原始字节，不能先反序列化再序列化）；
//  2. 用本地订单所在链的 secretKey 验签：
//     base64(HMAC-SHA256(secretKey, uuid + timestamp + rawBody))，
//     uuid / timestamp / sign 分别来自请求头 hashnut-webhook-uuid / hashnut-webhook-timestamp / hashnut-webhook-sign；
//  3. 不读通知里的 state —— v4.1 订单的通知只有 payOrderId、merchantOrderId、accessSign，
//     v4.0 订单虽带 state 也可能已过时 —— 统一调查询接口取当前状态；
//  4. 处理完才回复纯文本 "success"。
//
// 应答规则（HashNut 侧）：HTTP 200 + "success" 表示已确认，订单随后进入 FINISH、支付页跳回商城；
// HTTP 200 但内容不是 "success" 会被判为终态失败、不再重试；HTTP 非 2xx 或网络错误才会按间隔重试。
// 所以这里凡是「暂时处理不了」的情况都返回 HTTP 500，让 HashNut 稍后重试。
func (h *NotifyHandler) HandleNotify(c *gin.Context) {
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.String(http.StatusBadRequest, "read body failed")
		return
	}

	var payload struct {
		PayOrderID      string `json:"payOrderId"`
		MerchantOrderID string `json:"merchantOrderId"`
		AccessSign      string `json:"accessSign"`
		// 仅 v4.0 订单的通知有 state，这里只用于日志，不参与业务判断
		State *int `json:"state,omitempty"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil || payload.PayOrderID == "" {
		c.String(http.StatusBadRequest, "invalid payload")
		return
	}
	log.Printf("[Notify] payOrderId=%s merchantOrderId=%s", payload.PayOrderID, payload.MerchantOrderID)

	// 1. 找本地订单（验签需要按订单所在链取 secretKey）
	order, err := h.store.FindOrderByPayOrderID(payload.PayOrderID)
	if err != nil {
		// 不是本商城的订单：无从验签也无需处理，回 success 让 HashNut 停止投递
		log.Printf("[Notify] order not found for payOrderId=%s, ignore", payload.PayOrderID)
		c.String(http.StatusOK, "success")
		return
	}

	apiKey, err := h.store.GetApiKey(order.BlockChain)
	if err != nil {
		// 配置问题：返回 500，修好配置后 HashNut 的重试还能送达
		log.Printf("[Notify] no API key for blockChain=%s", order.BlockChain)
		c.String(http.StatusInternalServerError, "api key not configured")
		return
	}

	// 2. 验签
	if !verifyNotifySign(apiKey.SecretKey, c.Request.Header, rawBody) {
		log.Printf("[Notify] invalid signature for payOrderId=%s", payload.PayOrderID)
		c.String(http.StatusUnauthorized, "invalid signature")
		return
	}
	if payload.MerchantOrderID != order.OrderNo {
		log.Printf("[Notify] merchantOrderId mismatch: notify=%s local=%s", payload.MerchantOrderID, order.OrderNo)
		c.String(http.StatusBadRequest, "merchantOrderId mismatch")
		return
	}

	// 已是终态：无需再查，直接确认
	if order.Status == "finish" || order.Status == "failed" ||
		order.Status == "expired" || order.Status == "canceled" {
		log.Printf("[Notify] order %s already in terminal status: %s", order.OrderNo, order.Status)
		c.String(http.StatusOK, "success")
		return
	}

	// 3. 查询订单当前状态（v4.1 查询接口对 v4.0 订单同样适用）。用本地保存的凭证查询。
	payOrder, err := h.getClient(apiKey.SecretKey).QueryOrderV41(&sdkmodel.QueryOrderRequest{
		PayOrderID:      order.PayOrderID,
		MerchantOrderID: order.OrderNo,
		AccessSign:      order.AccessSign,
	})
	if err != nil {
		log.Printf("[Notify] query order failed, ask HashNut to retry: %v", err)
		c.String(http.StatusInternalServerError, "query order failed")
		return
	}

	stateInt, _ := payOrder.State.Int64()
	newStatus := mapState(int(stateInt))
	payTxID := payOrder.PayTxID
	log.Printf("[Notify] order %s query result: state=%d payTxId=%s -> status=%s",
		order.OrderNo, stateInt, payTxID, newStatus)

	if newStatus != order.Status {
		if err := h.store.UpdateOrderStatus(order.OrderNo, newStatus, payTxID); err != nil {
			log.Printf("[Notify] update order failed, ask HashNut to retry: %v", err)
			c.String(http.StatusInternalServerError, "update order failed")
			return
		}
	}

	// 4. 处理完成，确认收到
	c.String(http.StatusOK, "success")
}

// verifyNotifySign 校验通知签名：base64(HMAC-SHA256(secretKey, uuid + timestamp + rawBody))。
//
// 不校验时间戳新鲜度：HashNut 重试时原样重放首次投递的 uuid / timestamp / 签名（最长约 2 小时），
// 按时间窗口拒绝会把正常重试也拒掉。重放本身无害——处理逻辑是「查询订单再更新」，天然幂等。
func verifyNotifySign(secretKey string, header http.Header, rawBody []byte) bool {
	uuid := header.Get("hashnut-webhook-uuid")
	timestamp := header.Get("hashnut-webhook-timestamp")
	sign := header.Get("hashnut-webhook-sign")
	if uuid == "" || timestamp == "" || sign == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secretKey))
	mac.Write([]byte(uuid + timestamp))
	mac.Write(rawBody)
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sign))
}

func mapState(state int) string {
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
