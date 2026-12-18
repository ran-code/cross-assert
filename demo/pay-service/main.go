// pay-service 是回归测试工具的被测服务 demo：支付链路。
//
// 定位：功能薄、接口全、场景完整——为工具提供稳定的被测服务。
// 行为确定性：同样的输入永远产生同样的状态码、日志行和存储状态，不掷骰子。
//
// 接口：
//
//	POST /api/orders              下单
//	POST /api/pay/pay             发起支付（触发异步下游调用）
//	POST /api/pay/callback        渠道回调（模拟第三方，异步到达）
//	GET  /api/orders/{orderId}    查询订单最终态
//	POST /api/orders/{orderId}/cancel  取消订单
//	GET  /health                  健康检查
//
// 异步链路：下单 → 发起支付 → 调下游支付渠道（可配置地址）→ 渠道回调 → 发货 → 最终态 SHIPPED
//
//	· PAY_GATEWAY_URL 指向 mock-gateway 时，demo 自己跑通完整链路
//	· PAY_GATEWAY_URL 指向插件端口时，工具接住下游调用并核对 legacy-v2 报文
//
// 事故复现：PAY_DEMO_ENV=beta/prod 时，下发路由字段 route 被填成 primary
// （模拟新需求把本该留空的字段填了值）；空值则是正确版。仅 HTTP 模式生效。
package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/context"
)

// ---------- 配置 ----------

type config struct {
	mysqlAddr   string
	mysqlUser   string
	mysqlPass   string
	mysqlDB     string
	redisAddr   string
	listenAddr  string
	gatewayURL  string
	gatewayMode string // http = HTTP JSON（默认）；tcp = 私有文本协议（经插件翻译）
	callbackURL string
	logDir      string
	demoEnv     string // 事故复现配置：beta/prod = 把下发路由字段填错；空 = 正确版
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	return config{
		mysqlAddr:   env("MYSQL_ADDR", "127.0.0.1:3306"),
		mysqlUser:   env("MYSQL_USER", "root"),
		mysqlPass:   os.Getenv("MYSQL_PASSWORD"), // 允许空密码
		mysqlDB:     env("MYSQL_DATABASE", "pay_demo"),
		redisAddr:   env("REDIS_ADDR", "127.0.0.1:6379"),
		listenAddr:  env("PAY_SERVICE_ADDR", ":8080"),
		gatewayURL:  env("PAY_GATEWAY_URL", "http://127.0.0.1:9091"),
		gatewayMode: env("PAY_GATEWAY_MODE", "http"), // tcp 模式时 PAY_GATEWAY_URL 填 host:port
		callbackURL: env("PAY_CALLBACK_URL", "http://127.0.0.1:8080/api/pay/callback"),
		logDir:      env("LOG_DIR", "./log"),
		demoEnv:     env("PAY_DEMO_ENV", ""),
	}
}

// ---------- 结构化日志（落盘，工具按 offset 增量读）----------

type logger struct {
	mu   sync.Mutex
	file *os.File
}

func newLogger(dir string) (*logger, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "pay-service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	return &logger{file: f}, nil
}

func (l *logger) line(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().Format("2006-01-02 15:04:05.000")
	fmt.Fprintf(l.file, "%s %s\n", ts, msg)
	log.Print(msg) // 同时输出 stdout，方便手动看
}

// ---------- 存储 ----------

type store struct {
	db    *sql.DB
	rdb   *redis.Client
	log   *logger
	http  *http.Client
	gwURL string
}

func newStore(c config, l *logger) (*store, error) {
	dsn := fmt.Sprintf("%s:%s@tcp(%s)/%s?charset=utf8mb4&parseTime=true",
		c.mysqlUser, c.mysqlPass, c.mysqlAddr, c.mysqlDB)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("mysql open: %w", err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("mysql ping: %w", err)
	}
	rdb := redis.NewClient(&redis.Options{Addr: c.redisAddr})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &store{
		db: db, rdb: rdb, log: l,
		http:  &http.Client{Timeout: 5 * time.Second},
		gwURL: c.gatewayURL,
	}, nil
}

func (s *store) setOrder(orderID, status, channel, traceID string, amount int64) error {
	_, err := s.db.Exec(`INSERT INTO orders (order_id, status, amount, channel, trace_id)
		VALUES (?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE status=VALUES(status), updated_at=NOW()`,
		orderID, status, amount, channel, traceID)
	if err != nil {
		return err
	}
	return s.rdb.Set(context.Background(), "pay:"+orderID+":status", status, 10*time.Minute).Err()
}

func (s *store) updateStatus(orderID, status string) error {
	_, err := s.db.Exec("UPDATE orders SET status=?, updated_at=NOW() WHERE order_id=?", status, orderID)
	if err != nil {
		return err
	}
	return s.rdb.Set(context.Background(), "pay:"+orderID+":status", status, 10*time.Minute).Err()
}

func (s *store) bumpRetry(orderID string) {
	_, _ = s.db.Exec("UPDATE orders SET retry_count=retry_count+1 WHERE order_id=?", orderID)
}

func (s *store) finishShip(orderID string) error {
	_, err := s.db.Exec("UPDATE orders SET status='SHIPPED', updated_at=NOW() WHERE order_id=?", orderID)
	if err != nil {
		return err
	}
	return s.rdb.Set(context.Background(), "pay:"+orderID+":result", "SUCCESS", 10*time.Minute).Err()
}

// ---------- 请求/响应 ----------

type orderReq struct {
	Amount  int64  `json:"amount"`
	Channel string `json:"channel"`
	TraceID string `json:"traceId"`
}

type orderView struct {
	Code       string `json:"code"`
	OrderID    string `json:"orderId"`
	Status     string `json:"status"`
	Amount     int64  `json:"amount"`
	Channel    string `json:"channel"`
	TraceID    string `json:"traceId"`
	RetryCount int    `json:"retryCount"`
}

var orderIDRe = regexp.MustCompile(`^ORDER-[0-9]{8}$`)

// ---------- 服务 ----------

type service struct {
	st   *store
	conf config
}

func (svc *service) createOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req orderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_JSON"})
		return
	}
	if req.Amount <= 0 || req.Channel == "" || req.TraceID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "MISSING_FIELD"})
		return
	}
	orderID := fmt.Sprintf("ORDER-%08d", time.Now().UnixNano()%100000000)
	if err := svc.st.setOrder(orderID, "CREATED", req.Channel, req.TraceID, req.Amount); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "DB_ERROR", "error": err.Error()})
		return
	}
	svc.st.log.line("order created orderId=%s channel=%s traceId=%s amount=%d", orderID, req.Channel, req.TraceID, req.Amount)
	svc.st.log.line("channel=%s", req.Channel)
	writeJSON(w, http.StatusOK, orderView{
		Code: "0", OrderID: orderID, Status: "CREATED",
		Amount: req.Amount, Channel: req.Channel, TraceID: req.TraceID,
	})
}

func (svc *service) pay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		OrderID string `json:"orderId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.OrderID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "MISSING_FIELD"})
		return
	}
	view, err := svc.getOrderView(req.OrderID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "NOT_FOUND"})
		return
	}
	if view.Status != "CREATED" {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "BAD_STATUS", "status": view.Status})
		return
	}
	if err := svc.st.updateStatus(req.OrderID, "PAYING"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "DB_ERROR"})
		return
	}
	svc.st.log.line("payment started orderId=%s", req.OrderID)

	// 异步：调下游支付渠道（legacy-v2 格式）
	go svc.callGateway(view)

	writeJSON(w, http.StatusOK, map[string]any{"code": "0", "status": "PAYING"})
}

// callGateway 调下游老版渠道；第一次超时重试，第二次成功由渠道回调。
// 两种渠道形态：http（HTTP JSON，默认）与 tcp（私有文本协议行，经插件翻译成 HTTP 发给工具）。
func (svc *service) callGateway(v orderView) {
	for attempt := 1; attempt <= 3; attempt++ {
		svc.st.log.line("gateway call#%d orderId=%s format=legacy-v2", attempt, v.OrderID)
		var ok bool
		if svc.conf.gatewayMode == "tcp" {
			ok = svc.callGatewayTCP(v)
		} else {
			ok = svc.callGatewayHTTP(v)
		}
		if ok {
			return // 等渠道回调推进到 PAID
		}
		svc.st.bumpRetry(v.OrderID)
		time.Sleep(100 * time.Millisecond) // 短延时，让报告里能看到重试痕迹
	}
	svc.st.log.line("gateway abandon orderId=%s", v.OrderID)
}

// callGatewayHTTP HTTP JSON 形态：POST {gateway}/legacy/pay。
// route 是下发路由：留空=按默认双通道下发；填 primary=只走主通道。
// PAY_DEMO_ENV=beta/prod 时故意填 primary，模拟"新需求把本该留空的字段填了值"。
func (svc *service) callGatewayHTTP(v orderView) bool {
	route := ""
	if svc.conf.demoEnv == "beta" || svc.conf.demoEnv == "prod" {
		route = "primary"
	}
	payload := map[string]any{
		"orderId": v.OrderID,
		"format":  "legacy-v2", // 事故核心：老渠道只认这个格式
		"traceId": v.TraceID,
		"amount":  v.Amount,
		"route":   route,
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, svc.st.gwURL+"/legacy/pay", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gateway", "legacy-v2")
	resp, err := svc.st.http.Do(req)
	if err != nil {
		svc.st.log.line("gateway error orderId=%s err=%v", v.OrderID, err)
		return false
	}
	var out struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		svc.st.log.line("gateway success orderId=%s", v.OrderID)
		return true
	}
	svc.st.log.line("gateway timeout orderId=%s status=%d", v.OrderID, resp.StatusCode)
	return false
}

// callGatewayTCP 私有文本协议形态：一行请求 PAY|orderId|amount|traceId，一行应答 OK|code / ERR|status。
// 接收方是 gateway-plugin（翻译官）：把文本协议翻译成 HTTP 发给工具，应答翻译回来。
func (svc *service) callGatewayTCP(v orderView) bool {
	conn, err := net.DialTimeout("tcp", svc.st.gwURL, 3*time.Second)
	if err != nil {
		svc.st.log.line("gateway error orderId=%s err=%v", v.OrderID, err)
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "PAY|%s|%d|%s\n", v.OrderID, v.Amount, v.TraceID)
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		svc.st.log.line("gateway error orderId=%s err=%v", v.OrderID, err)
		return false
	}
	reply = strings.TrimSpace(reply)
	if strings.HasPrefix(reply, "OK") {
		svc.st.log.line("gateway success orderId=%s reply=%s", v.OrderID, reply)
		return true
	}
	svc.st.log.line("gateway timeout orderId=%s reply=%s", v.OrderID, reply)
	return false
}

// callback 模拟第三方回调入口——工具接管时由 then 里的 sync 主动调这个接口。
func (svc *service) callback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		OrderID string `json:"orderId"`
		Result  string `json:"result"`
		TradeNo string `json:"tradeNo"`
		TraceID string `json:"traceId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.OrderID == "" || req.Result != "SUCCESS" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_CALLBACK"})
		return
	}
	view, err := svc.getOrderView(req.OrderID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "NOT_FOUND"})
		return
	}
	if view.Status != "PAYING" {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "BAD_STATUS", "status": view.Status})
		return
	}
	if err := svc.st.updateStatus(req.OrderID, "PAID"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "DB_ERROR"})
		return
	}
	svc.st.log.line("payment confirmed orderId=%s tradeNo=%s", req.OrderID, req.TradeNo)

	// 异步发货 → 最终态 SHIPPED
	go svc.fulfill(view)

	writeJSON(w, http.StatusOK, map[string]any{"code": "0"})
}

func (svc *service) fulfill(v orderView) {
	time.Sleep(200 * time.Millisecond) // 模拟发货耗时，给收尾 assert 一个可观测的时序
	if err := svc.st.finishShip(v.OrderID); err != nil {
		svc.st.log.line("ship failed orderId=%s err=%v", v.OrderID, err)
		return
	}
	svc.st.log.line("order shipped orderId=%s", v.OrderID)
}

func (svc *service) getOrder(orderID string, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !orderIDRe.MatchString(orderID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_ID"})
		return
	}
	view, err := svc.getOrderView(orderID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "NOT_FOUND"})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (svc *service) getOrderView(orderID string) (orderView, error) {
	var v orderView
	err := svc.st.db.QueryRow(`SELECT order_id, status, amount, channel, trace_id, retry_count
		FROM orders WHERE order_id=?`, orderID).Scan(
		&v.OrderID, &v.Status, &v.Amount, &v.Channel, &v.TraceID, &v.RetryCount)
	if err != nil {
		return v, err
	}
	v.Code = "0"
	return v, nil
}

func (svc *service) cancel(orderID string, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !orderIDRe.MatchString(orderID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_ID"})
		return
	}
	view, err := svc.getOrderView(orderID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "NOT_FOUND"})
		return
	}
	if view.Status != "CREATED" && view.Status != "PAYING" {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "BAD_STATUS", "status": view.Status})
		return
	}
	if err := svc.st.updateStatus(orderID, "CANCELLED"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "DB_ERROR"})
		return
	}
	svc.st.log.line("order cancelled orderId=%s", orderID)
	writeJSON(w, http.StatusOK, map[string]any{"code": "0"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	c := loadConfig()
	l, err := newLogger(c.logDir)
	if err != nil {
		log.Fatalf("logger: %v", err)
	}
	st, err := newStore(c, l)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	svc := &service{st: st, conf: c}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/orders", svc.createOrder)
	mux.HandleFunc("/api/pay/pay", svc.pay)
	mux.HandleFunc("/api/pay/callback", svc.callback)
	mux.HandleFunc("/api/orders/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/orders/")
		parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
		switch {
		case len(parts) == 1 && parts[0] != "":
			svc.getOrder(parts[0], w, r)
		case len(parts) == 2 && parts[1] == "cancel":
			svc.cancel(parts[0], w, r)
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "UP"})
	})

	l.line("pay-service listening on %s gateway=%s", c.listenAddr, c.gatewayURL)
	if err := http.ListenAndServe(c.listenAddr, mux); err != nil {
		log.Fatal(err)
	}
}
