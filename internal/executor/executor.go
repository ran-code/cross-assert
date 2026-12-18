// Package executor：一期任务 7——动作执行器（sync）。
//
// request 形态：发 HTTP 请求到 target.base_url（变量已替换、超时可控、提取 var）、执行同步断言。
// exec 形态由 runner 的 runExecStep 处理（driver 写操作），不经过本执行器。
//
// 失败归属：
//
//	request 打被测服务，未达/响应不符 → 退出码 1（正是要暴露的）
//	变量未定义/格式非法 → 退出码 2（编排错误）
//	JSONPath 提取落空 → 退出码 1（与"响应少字段"同现象同码）
package executor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ran-code/cross-assert/internal/asserter"
	"github.com/ran-code/cross-assert/internal/testcase"
	"github.com/ran-code/cross-assert/internal/variable"
)

// ExitCode 三类退出码。
type ExitCode int

const (
	OK       ExitCode = 0 // 全部通过
	CaseFail ExitCode = 1 // 响应与期望不符（被测服务的错）
	ToolErr  ExitCode = 2 // 配置/环境/编排错误（工具或环境的错）
)

// SyncOutcome 一个 sync 步骤的执行结果（报告素材）。
type SyncOutcome struct {
	OK         bool
	Code       ExitCode
	Desc       string   // 失败原因一句话
	Diffs      []string // 断言差异（退出码 1 时）
	ReqMethod  string
	ReqPath    string
	ReqBody    string
	RespStatus int
	RespBody   string            // 响应 body 原文（截断后）
	RespHeader map[string]string // 响应头（键小写，多值逗号折叠；$.header 提取用）
	DurationMS int64
	Extracted  map[string]any // 本步提取的变量
	AssertDesc string         // response 断言规则摘要（变量替换后，pass/fail 都填——报告展示"验了什么"）
	ActualDesc string         // 实际响应摘要（pass/fail 都填）
}

// SyncExecutor request 形态执行器。
type SyncExecutor struct {
	BaseURL  string
	Client   *http.Client // 超时由 Client.Timeout 控制
	Resolver *variable.Resolver
}

// RunSync 执行一个 sync 步骤的 request 形态。exec 形态由 runner 在调用本方法前分流。
// varStore 是当前用例的变量表——提取的变量写进去，归属本用例。
func (e *SyncExecutor) RunSync(st *testcase.Step, delayMS int, varStore *variable.Store) *SyncOutcome {
	out := &SyncOutcome{OK: false, Code: CaseFail}
	r := st.Request

	// 1. 变量替换（{{var}} / 生成表达式）
	method, err := replaceStr(r.Method, e.Resolver)
	if err != nil {
		out.Code = ToolErr
		out.Desc = err.Error()
		return out
	}
	path, err := replaceStr(r.Path, e.Resolver)
	if err != nil {
		out.Code = ToolErr
		out.Desc = err.Error()
		return out
	}
	headers := map[string]string{}
	for k, v := range r.Header {
		nv, err := replaceStr(v, e.Resolver)
		if err != nil {
			out.Code = ToolErr
			out.Desc = err.Error()
			return out
		}
		headers[k] = fmt.Sprint(nv)
	}
	bodyVal, err := e.Resolver.ReplaceValue(r.Body)
	if err != nil {
		out.Code = ToolErr
		out.Desc = err.Error()
		return out
	}
	out.ReqMethod, out.ReqPath = method, path

	// 2. body 序列化
	var bodyReader io.Reader
	if bodyVal != nil {
		b, err := json.Marshal(bodyVal)
		if err != nil {
			out.Code = ToolErr
			out.Desc = fmt.Sprintf("body 序列化失败：%v", err)
			return out
		}
		out.ReqBody = string(b)
		bodyReader = bytes.NewReader(b)
	}

	// 3. 发请求
	url := strings.TrimSuffix(e.BaseURL, "/") + path
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		out.Code = ToolErr
		out.Desc = fmt.Sprintf("构造请求失败：%v", err)
		return out
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if bodyReader != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	start := time.Now()
	resp, err := e.Client.Do(req)
	out.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Desc = fmt.Sprintf("请求未达：%v（url=%s）——被测服务不可达或超时", err, url)
		return out
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 4096 {
		out.RespBody = string(raw[:4096]) + "…(截断)"
	} else {
		out.RespBody = string(raw)
	}
	out.RespStatus = resp.StatusCode
	out.RespHeader = map[string]string{}
	for k, v := range resp.Header {
		out.RespHeader[strings.ToLower(k)] = strings.Join(v, ", ")
	}

	// 4. 解析响应 JSON（非 JSON 保留原文）
	var respBody any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &respBody); err != nil {
			respBody = out.RespBody // 非 JSON：按原文比对
		}
	}

	// 5. 提取变量（响应返回后、断言前；保留原始 JSON 类型）
	// 路径显式写部位：$.header.头名 / $.body.字段路径，只从本次响应提取。
	// 格式非法加载期已拦，此处兜底；落空 = 响应结构与预期不符（退出码 1）。
	if len(st.Var) > 0 {
		out.Extracted = map[string]any{}
		for name, p := range st.Var {
			src, rest, err := variable.SplitExtractPath(p)
			if err != nil {
				out.Code = ToolErr
				out.Desc = "提取路径不合法：" + err.Error()
				return out
			}
			root, ok := extractRoot(out, src)
			if !ok {
				out.Code = CaseFail
				out.Desc = fmt.Sprintf("提取落空：%s（对应报文不存在或不是 JSON）——退出码 1", p)
				return out
			}
			v, ok := variable.Extract(root, rest)
			if !ok {
				out.Code = CaseFail
				out.Desc = fmt.Sprintf("提取落空：%s（该路径下没有值）——退出码 1", p)
				return out
			}
			varStore.Set(name, v)
			out.Extracted[name] = v
		}
	}

	// 6. delay_ms：断言前观测等待
	if delayMS > 0 {
		time.Sleep(time.Duration(delayMS) * time.Millisecond)
	}

	// 7. response 断言（期望值里的 {{var}} 先替换——request/assert/match/mock_response 都能引用变量）
	if st.Assert != nil && st.Assert.Response != nil {
		ra := st.Assert.Response
		if ra.Status != nil && resp.StatusCode != *ra.Status {
			out.Diffs = append(out.Diffs, fmt.Sprintf("response.status：期望 %d，实际 %d", *ra.Status, resp.StatusCode))
		}
		for k, v := range ra.Header {
			nv, err := replaceStr(v, e.Resolver)
			if err != nil {
				out.Code = ToolErr
				out.Desc = err.Error()
				return out
			}
			if got := resp.Header.Get(k); got != fmt.Sprint(nv) {
				out.Diffs = append(out.Diffs, fmt.Sprintf("response.header.%s：期望 %q，实际 %q", k, nv, got))
			}
		}
		expBody := any(nil)
		if ra.Body != nil {
			eb, err := e.Resolver.ReplaceValue(ra.Body)
			if err != nil {
				out.Code = ToolErr
				out.Desc = err.Error()
				return out
			}
			expBody = eb
			out.Diffs = append(out.Diffs, asserter.Check(respBody, expBody)...)
		}
		out.AssertDesc = assertRuleDesc(ra, expBody)
		out.ActualDesc = fmt.Sprintf("status=%d body=%s", resp.StatusCode, out.RespBody)
		if len(out.Diffs) == 0 {
			out.OK = true
		}
		return out
	}
	out.OK = true
	return out
}

// extractRoot 按 $.header / $.body 定位提取根：header 返回响应头字符串表（键小写），body 返回解析后的响应 JSON。
// body 不是合法 JSON / 为空 → 落空。
func extractRoot(out *SyncOutcome, src variable.ExtractSource) (any, bool) {
	switch src {
	case variable.SrcRespHeader:
		return headerAsAny(out.RespHeader), out.RespHeader != nil
	case variable.SrcRespBody:
		return parseJSONRoot(out.RespBody)
	}
	return nil, false
}

// headerAsAny 响应头表转成 variable.Extract 认的 map[string]any（键已小写）。
func headerAsAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func parseJSONRoot(raw string) (any, bool) {
	if raw == "" {
		return nil, false
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, false
	}
	return v, true
}

// replaceStr 字符串变量替换；非字符串原样返回。
func replaceStr(s string, r *variable.Resolver) (string, error) {
	v, err := r.ReplaceString(s)
	if err != nil {
		return "", err
	}
	if str, ok := v.(string); ok {
		return str, nil
	}
	return fmt.Sprint(v), nil
}

// assertRuleDesc response 断言规则一行摘要（变量替换后）：验了什么、期望什么。
func assertRuleDesc(ra *testcase.ResponseAssert, expBody any) string {
	parts := []string{}
	if ra.Status != nil {
		parts = append(parts, fmt.Sprintf("status=%d", *ra.Status))
	}
	for k, v := range ra.Header {
		parts = append(parts, fmt.Sprintf("header.%s=%v", k, v))
	}
	if expBody != nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(expBody)
		parts = append(parts, fmt.Sprintf("body=%s", truncate(strings.TrimSpace(buf.String()), 200)))
	}
	return strings.Join(parts, " ")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…(截断)"
}
