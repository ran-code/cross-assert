// gateway-plugin 是插件形态的最小示例：翻译官。
//
// 架构（文档 v0.23 插件架构）：工具 = 假下游，插件 = 翻译官。
// 被测服务用私有协议调插件，插件把它翻译成一条普通 HTTP 请求发给
// 测试工具的监听端口，同步等应答，再把应答翻译回私有协议。
// 工具不知道插件存在——插件发的就是一条普通 HTTP 请求（method/路径/头/body）。
//
// 文本协议（一行请求、一行应答，最简单的行协议）：
//
//	请求：PAY|<orderId>|<amount>|<traceId>
//	应答：OK|<code>     渠道受理成功
//	      ERR|<status>  渠道失败（翻译自工具 mock 应答的 HTTP 状态码）
//
// 翻译规则：POST <tool>/legacy/pay，头 X-Gateway: legacy-v2，
// body 与被测服务 HTTP 形态同构 {orderId, format: legacy-v2, traceId, amount}——
// 这样工具侧的 expect 匹配规则在两种形态下完全一致。
//
// 环境变量：PLUGIN_ADDR（默认 :19090）、TOOL_URL（默认 http://127.0.0.1:18080）。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	addr := env("PLUGIN_ADDR", ":19090")
	toolURL := env("TOOL_URL", "http://127.0.0.1:18080")

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("gateway-plugin listening on %s tool=%s", addr, toolURL)
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Fatalf("accept: %v", err)
		}
		go handle(conn, toolURL) // 一连接一请求：读一行 → 翻译 → 应答一行 → 关闭
	}
}

// handle 收一行私有协议，翻译成 HTTP 发给工具，把工具应答翻译回一行文本。
func handle(conn net.Conn, toolURL string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		if err != io.EOF {
			log.Printf("read: %v", err)
		}
		return
	}
	reply := translate(strings.TrimSpace(line), toolURL)
	fmt.Fprintf(conn, "%s\n", reply)
	log.Printf("req=%q -> %q", strings.TrimSpace(line), reply)
}

// translate 私有协议 → 工具 HTTP → 私有协议。
func translate(line, toolURL string) string {
	fields := strings.Split(line, "|")
	if len(fields) != 4 || fields[0] != "PAY" {
		return "ERR|BAD_PROTOCOL"
	}
	amount, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return "ERR|BAD_AMOUNT"
	}
	body, _ := json.Marshal(map[string]any{
		"orderId": fields[1],
		"format":  "legacy-v2", // 老渠道只认这个格式——与被测服务 HTTP 形态同构
		"traceId": fields[3],
		"amount":  amount,
	})
	req, err := http.NewRequest(http.MethodPost, toolURL+"/legacy/pay", strings.NewReader(string(body)))
	if err != nil {
		return "ERR|BAD_REQUEST"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gateway", "legacy-v2")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "ERR|TOOL_UNREACHABLE"
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var out struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return "OK|" + out.Code
	}
	return fmt.Sprintf("ERR|%d", resp.StatusCode)
}
