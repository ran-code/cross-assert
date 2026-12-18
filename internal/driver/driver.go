// Package driver：一期任务 3——store driver 统一调用模块。
//
// 两种形态并存（工具按 driver 值自动识别，不加配置字段）：
//   - 命令行：fork 进程，stdin 写请求 JSON、stdout 读响应 JSON
//     （官方内置类型 fork 工具自身 `driver` 子命令——官方 driver 工具自带）
//   - HTTP：POST 请求 JSON、读响应 JSON（driver: http(s)://...）
//
// 失败语义（一律退出码 2）：命令行退出码非 0、HTTP 非 2xx、JSON 解析失败、
// 超时（driver_timeout_ms）。工具不理解 query/scripts/run 语法，只透传。
package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ran-code/cross-assert/internal/config"
)

// Request 两种形态共用的请求报文。config 通用字段原样透传（${ENV} 已在加载期替换，
// 密码是替换后的原文，driver 按自己的协议拼串、编码、解密）。
type Request struct {
	Action  string         `json:"action"` // query / reset / exec
	Type    string         `json:"type"`
	Config  map[string]any `json:"config,omitempty"`
	Query   string         `json:"query,omitempty"`   // action=query
	Scripts []string       `json:"scripts,omitempty"` // action=reset：reset.file 内容列表（传内容不传路径）
	Run     string         `json:"run,omitempty"`     // action=reset 内联语句 / action=exec 写语句
}

// Response 两种形态共用的响应报文。data 为数组（query 行集）或标量/对象（exec 的 rows_affected 等）。
type Response struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

// RowsAffected 从 exec/reset 响应里取受影响行数（driver 放在 data.rows_affected）。
func (r *Response) RowsAffected() (int64, bool) {
	m, ok := r.Data.(map[string]any)
	if !ok {
		return 0, false
	}
	v, ok := m["rows_affected"].(float64)
	if !ok {
		return 0, false
	}
	return int64(v), true
}

// IsHTTP 判断 driver 值是否 HTTP 形态。
func IsHTTP(d string) bool {
	return strings.HasPrefix(d, "http://") || strings.HasPrefix(d, "https://")
}

// Call 调一次 driver。超时按 timeoutMS（driver_timeout_ms）约束。
// rootDir：driver 子进程的工作目录 = 项目根目录——透传 config 里的相对路径
// （driver 专属语义，工具不解析）由此统一相对根目录解析。
func Call(store *config.Store, req *Request, timeoutMS int, rootDir string) (*Response, error) {
	if IsHTTP(store.Driver) {
		return callHTTP(store.Driver, req, timeoutMS)
	}
	// 命令行形态：官方内置类型（未配 driver）fork 工具自身 driver 子命令；
	// 用户自定义 fork 配的路径。
	path := store.Driver
	var args []string
	if path == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("定位官方 driver（工具自身）失败：%v", err)
		}
		path = self
		args = []string{"driver"}
	}
	return callCLI(path, args, req, timeoutMS, rootDir)
}

func callCLI(path string, args []string, req *Request, timeoutMS int, rootDir string) (*Response, error) {
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("driver 请求序列化失败：%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = rootDir
	cmd.Stdin = bytes.NewReader(reqBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("driver 超时（>%dms）", timeoutMS)
		}
		// 退出码非 0 也先尝试解析 stdout——driver 通常已写出 ok:false + error，
		// 别把真实原因吞成 "exit status N"。
		var resp Response
		if json.Unmarshal(stdout.Bytes(), &resp) == nil && !resp.OK {
			return nil, fmt.Errorf("driver 返回失败（退出码 %d）：%s", cmd.ProcessState.ExitCode(), resp.Error)
		}
		return nil, fmt.Errorf("driver 进程失败：%v（stderr: %s）", err, strings.TrimSpace(stderr.String()))
	}
	var resp Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("driver 响应 JSON 解析失败：%v（stdout: %.200s）", err, stdout.String())
	}
	if !resp.OK {
		return nil, fmt.Errorf("driver 返回失败：%s", resp.Error)
	}
	return &resp, nil
}

func callHTTP(url string, req *Request, timeoutMS int) (*Response, error) {
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("driver 请求序列化失败：%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBytes))
	if err != nil {
		return nil, fmt.Errorf("driver HTTP 请求构造失败：%v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("driver HTTP 超时（>%dms）", timeoutMS)
		}
		return nil, fmt.Errorf("driver HTTP 调用失败：%v", err)
	}
	defer httpResp.Body.Close()
	body, _ := io.ReadAll(httpResp.Body)
	if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
		// 非 2xx 也先尝试解析响应体——driver 可能带 ok:false + error，别只报状态码
		var resp Response
		if json.Unmarshal(body, &resp) == nil && !resp.OK {
			return nil, fmt.Errorf("driver 返回失败（HTTP %d）：%s", httpResp.StatusCode, resp.Error)
		}
		return nil, fmt.Errorf("driver HTTP 非 2xx：%d", httpResp.StatusCode)
	}
	var resp Response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("driver HTTP 响应 JSON 解析失败：%v", err)
	}
	if !resp.OK {
		return nil, fmt.Errorf("driver 返回失败：%s", resp.Error)
	}
	return &resp, nil
}
