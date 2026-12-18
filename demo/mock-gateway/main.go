// mock-gateway 模拟老版本支付渠道（legacy-v2）。
//
// 行为确定性：按 orderId 计数，第一次返回 504（模拟超时），第二次返回 200
// 并异步回调被测服务；之后一直 200 并回调。同样的输入永远得到同样的行为。
//
// 事故复现（PAY_DEMO_ENV）：
//   - 空（默认）：按上面的确定性行为跑，route 字段不影响——正确版
//   - beta：网络全通，route=primary（字段被填错）照样成功——"测试环境看不出"
//   - prod：主通道隔离，route=primary 每次都失败、不回调——"上线才炸"
//
// 错的是同一个参数，炸不炸取决于环境，这就是那次真实事故的机理。
//
// 两种用法：
//  1. demo 独立跑：PAY_GATEWAY_URL 指向本服务，完整链路自己跑通
//  2. 工具接管：PAY_GATEWAY_URL 指向插件端口，本服务不再参与
//     ——工具按 expect 的 mock_response 应答，并由 then 里的 sync 模拟回调
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

type payRequest struct {
	OrderID string `json:"orderId"`
	Format  string `json:"format"`
	TraceID string `json:"traceId"`
	Amount  int64  `json:"amount"`
	Route   string `json:"route"` // 下发路由：空=双通道；primary=只走主通道
}

type callbackRequest struct {
	OrderID string `json:"orderId"`
	Result  string `json:"result"`
	TradeNo string `json:"tradeNo"`
	TraceID string `json:"traceId"`
}

type gateway struct {
	mu      sync.Mutex
	calls   map[string]int
	client  *http.Client
	demoEnv string // beta/prod：模拟环境差异，生产主通道隔离
}

func newGateway(demoEnv string) *gateway {
	return &gateway{
		calls:   make(map[string]int),
		client:  &http.Client{Timeout: 5 * time.Second},
		demoEnv: demoEnv,
	}
}

func (g *gateway) count(orderID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[orderID]++
	return g.calls[orderID]
}

func (g *gateway) stats(orderID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[orderID]
}

// legacyPay 接收老格式支付请求。
// 老渠道只认 format=legacy-v2 —— 发 v3 会直接被拒（对应工具要抓的事故类型）。
func (g *gateway) legacyPay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req payRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.OrderID == "" || req.Format == "" {
		http.Error(w, "orderId and format required", http.StatusBadRequest)
		return
	}
	if req.Format != "legacy-v2" {
		// 事故现场：新格式发到老渠道 → 明确拒绝，日志可查
		log.Printf("REJECT format=%s orderId=%s traceId=%s (only legacy-v2 accepted)", req.Format, req.OrderID, req.TraceID)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"code": "BAD_FORMAT", "expect": "legacy-v2", "actual": req.Format,
		})
		return
	}

	n := g.count(req.OrderID)
	log.Printf("CALL#%d orderId=%s format=%s traceId=%s amount=%d route=%q env=%s",
		n, req.OrderID, req.Format, req.TraceID, req.Amount, req.Route, g.demoEnv)

	// 生产环境主通道网络隔离：字段被填成 primary（只走主通道）时连不通，
	// 每次都失败、不回调——订单永远停在 PAYING。beta 环境网络全通，同样参数照常成功。
	// 这正是真实事故里"测试环境看不出、上线才炸"的机理：错的是参数，炸的是特定环境。
	if g.demoEnv == "prod" && req.Route == "primary" {
		log.Printf("REJECT route=primary env=prod orderId=%s (main channel unreachable)", req.OrderID)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"code": "CHANNEL_UNREACHABLE", "route": req.Route,
		})
		return
	}

	if n == 1 {
		// 第一次：模拟下游超时，触发被测服务自己的重试
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"code": "GATEWAY_TIMEOUT"})
		return
	}

	// 第二次及以后：成功，应答后异步回调被测服务
	callbackURL := os.Getenv("PAY_CALLBACK_URL")
	if callbackURL == "" {
		callbackURL = "http://127.0.0.1:8080/api/pay/callback"
	}
	cb := callbackRequest{
		OrderID: req.OrderID,
		Result:  "SUCCESS",
		TradeNo: fmt.Sprintf("ALI-%s", req.OrderID),
		TraceID: req.TraceID,
	}
	go g.callback(callbackURL, cb)

	writeJSON(w, http.StatusOK, map[string]any{
		"code": "SUCCESS", "tradeNo": cb.TradeNo,
	})
}

func (g *gateway) callback(url string, cb callbackRequest) {
	body, _ := json.Marshal(cb)
	resp, err := g.client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		log.Printf("CALLBACK FAILED orderId=%s err=%v", cb.OrderID, err)
		return
	}
	defer resp.Body.Close()
	log.Printf("CALLBACK orderId=%s status=%d", cb.OrderID, resp.StatusCode)
}

func (g *gateway) statsHandler(w http.ResponseWriter, r *http.Request) {
	orderID := r.URL.Query().Get("orderId")
	g.mu.Lock()
	defer g.mu.Unlock()
	if orderID == "" {
		writeJSON(w, http.StatusOK, g.calls)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{orderID: g.calls[orderID]})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	addr := os.Getenv("MOCK_GATEWAY_ADDR")
	if addr == "" {
		addr = ":9091"
	}
	demoEnv := os.Getenv("PAY_DEMO_ENV")
	g := newGateway(demoEnv)
	mux := http.NewServeMux()
	mux.HandleFunc("/legacy/pay", g.legacyPay)
	mux.HandleFunc("/stats", g.statsHandler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "UP"})
	})

	log.Printf("mock-gateway listening on %s demoEnv=%q", addr, demoEnv)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
