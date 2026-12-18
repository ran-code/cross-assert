// Package listener：一期任务 8+9+10——内置 HTTP 端口（多个）、调用接入、期望项挂载与命中。
//
// 命中机制：
//
//	按需挂载（前置 sync 执行前）/ 两层命中（url 认不认识 → 参数对不对）/ FIFO 命中
//	sticky 粘滞复用 / optional 可缺省 / allow_extra 容忍超出 / 陌生调用只记录不失败
//	等待结束本批 expect 作废（sticky 同废）/ 命中满完成条件只算本步骤 expect
package listener

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ran-code/cross-assert/internal/asserter"
	"github.com/ran-code/cross-assert/internal/testcase"
)

// CallRecord 一次到达调用的记录（报告素材）。
type CallRecord struct {
	ArrivePort  string // 到达端口（报告要求记录）
	Method      string
	URL         string // 不含 query string
	Header      map[string]string
	Body        any
	Matched     bool   // 是否命中期望项
	Which       string // 命中的期望项描述
	Ignored     bool   // 陌生调用
	Extra       bool   // 命中满后的额外调用
	ParamErr    string // url 认识但参数不符的差异描述
	RespStatus  int    // 本工具给出的 mock 应答状态码（现场还原：被测服务收到了什么）
	RespBody    any    // mock 应答 body
	RespDelayMS int64  // mock 应答 delay
}

// liveExpect 一个已挂载期望项的运行态。
type liveExpect struct {
	spec *testcase.Expect
	hits int // 已命中次数（sticky 持续累计）
}

// Batch 一个 async 挂载的一批期望项。
type Batch struct {
	CaseID    string
	StepIdx   int
	Expects   []*liveExpect
	Done      chan struct{} // 命中满（完成条件满足）时 close
	Fatal     string        // 等待期间发生的参数不符/意外调用
	Calls     []*CallRecord // 命中的调用记录
	Mismatch  []*CallRecord // 参数不符的调用（不属于命中，快照还原现场用）
	LogPos    int64         // 挂载时刻（= 触发 sync 步骤开始）的日志 offset——内层 log 断言窗口基点
	InnerFail []string      // 内层断言差异（命中时刻记账，等待结束统一判定）
}

// Pool 全部活跃批次。不区分请求从哪个端口来——所有端口的 handler 共用一个 Pool。
type Pool struct {
	mu      sync.Mutex
	batches []*Batch
	ignored []*CallRecord // 陌生调用（跨批次记录）

	// InnerAssert 内层断言钩子（runner 设置）：命中那一刻同步执行 assert.assert
	// （log 窗口读 [Batch.LogPos, 命中时刻)、不推进共享 offset + store 走 driver）。
	// 返回差异列表，记账到 batch.InnerFail，到 async 等待结束统一判定。
	InnerAssert func(b *Batch, expectIdx int, url string, ab *testcase.AssertBlock) []string
}

func NewPool() *Pool { return &Pool{} }

// Mount 挂载一个 async 的期望项（执行其前置 sync 之前调用）。expects 已做过变量替换。
func (p *Pool) Mount(caseID string, stepIdx int, expects []testcase.Expect) *Batch {
	b := &Batch{CaseID: caseID, StepIdx: stepIdx, Done: make(chan struct{})}
	for i := range expects {
		b.Expects = append(b.Expects, &liveExpect{spec: &expects[i]})
	}
	p.mu.Lock()
	p.batches = append(p.batches, b)
	p.mu.Unlock()
	return b
}

// Discard 作废一个批次（async 等待结束：通过或超时，sticky 同废）。
func (p *Pool) Discard(b *Batch) {
	p.mu.Lock()
	for i, x := range p.batches {
		if x == b {
			p.batches = append(p.batches[:i], p.batches[i+1:]...)
			break
		}
	}
	p.mu.Unlock()
	select {
	case <-b.Done:
	default:
		close(b.Done)
	}
}

// Completed 完成条件（只算本批次 expect）：所有非 optional 项中，
// 非 sticky 的命中满、sticky 的至少命中过一次；optional 不计入。
func (b *Batch) Completed() bool {
	for _, e := range b.Expects {
		if e.spec.Optional {
			continue
		}
		if e.spec.Sticky {
			if e.hits == 0 {
				return false
			}
			continue
		}
		if e.hits < 1 {
			return false
		}
	}
	return true
}

// Missing 未命中满的必等期望项描述（optional 不计；sticky 命中过一次即算满足）。
func (b *Batch) Missing() []string {
	var out []string
	for i, e := range b.Expects {
		if e.spec.Optional {
			continue
		}
		if e.spec.Sticky && e.hits > 0 {
			continue
		}
		if e.hits == 0 {
			out = append(out, fmt.Sprintf("assert[%d] url=%s（未命中）", i, e.spec.Match.URL))
		}
	}
	return out
}

// CallCount 等待期间收到的命中调用次数。
func (b *Batch) CallCount() int { return len(b.Calls) }

// IgnoredCount 陌生调用总数（记录但不判定的）。
func (p *Pool) IgnoredCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.ignored)
}

// HandleRequest 请求接入：两层命中判定 + 记录。
// 返回（应答状态码、应答体、应答延迟毫秒、调用记录）。
func (p *Pool) HandleRequest(method, path, arrivePort string, header map[string]string, body any) (int, map[string]any, int64, *CallRecord) {
	rec := &CallRecord{
		ArrivePort: arrivePort,
		Method:     method,
		URL:        path,
		Header:     header,
		Body:       body,
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	// 第一层（认不认识）：url（+声明的 method）在活跃期望项里出现过
	type candidate struct {
		b *Batch
		e *liveExpect
	}
	var cands []candidate
	for _, b := range p.batches {
		for _, e := range b.Expects {
			if matchURL(e.spec.Match.URL, path) && (e.spec.Match.Method == "" || strings.EqualFold(e.spec.Match.Method, method)) {
				cands = append(cands, candidate{b, e})
			}
		}
	}
	if len(cands) == 0 {
		// 决策 6：陌生调用——记录 + 通用应答，不失败不影响判定
		rec.Ignored = true
		rec.RespStatus = 200
		rec.RespBody = map[string]any{"code": -1, "error": "unexpected_call"}
		p.ignored = append(p.ignored, rec)
		return 200, map[string]any{"code": -1, "error": "unexpected_call"}, 0, rec
	}

	// 第二层（参数对不对）：FIFO——声明顺序最靠前且未命中满的项
	for _, c := range cands {
		e := c.e
		full := e.hits >= 1 && !e.spec.Sticky
		if full && e.spec.AllowExtra {
			// 决策 5：额外调用记录 + 同一应答，不失败
			rec.Extra = true
			rec.Matched = true
			rec.Which = expectDesc(c.b, e)
			rec.RespStatus = e.spec.MockResponse.Status
			rec.RespBody = e.spec.MockResponse.Body
			rec.RespDelayMS = int64(e.spec.MockResponse.DelayMS)
			e.hits++
			return e.spec.MockResponse.Status, bodyToMap(e.spec.MockResponse.Body), int64(e.spec.MockResponse.DelayMS), rec
		}
		if full {
			continue // 命中满且不容忍 → FIFO 跳过，留给"意外调用"判定
		}
		// 参数核对
		if errStr := matchParams(e.spec.Match, method, header, body); errStr != "" {
			rec.ParamErr = errStr
			rec.RespStatus = 500
			rec.RespBody = map[string]any{"code": -2, "error": "param_mismatch"}
			c.b.Mismatch = append(c.b.Mismatch, rec) // 快照还原现场：不符调用本身也要能看见
			// 决策 3：url 认识参数不符 → 退出码 1，报告期望 vs 实际
			c.b.Fatal = fmt.Sprintf("期望项 %s 参数不符：\n%s", expectDesc(c.b, e), errStr)
			return 500, map[string]any{"code": -2, "error": "param_mismatch"}, 0, rec
		}
		// 命中
		rec.Matched = true
		rec.Which = expectDesc(c.b, e)
		e.hits++
		rec.RespStatus = e.spec.MockResponse.Status
		rec.RespBody = e.spec.MockResponse.Body
		rec.RespDelayMS = int64(e.spec.MockResponse.DelayMS)
		c.b.Calls = append(c.b.Calls, rec)
		// 内层断言：命中那一刻同步执行，结果记账，到 async 等待结束统一判定
		if e.spec.Assert != nil && p.InnerAssert != nil {
			idx := -1
			for i, x := range c.b.Expects {
				if x == e {
					idx = i
					break
				}
			}
			if diffs := p.InnerAssert(c.b, idx, e.spec.Match.URL, e.spec.Assert); len(diffs) > 0 {
				c.b.InnerFail = append(c.b.InnerFail,
					fmt.Sprintf("assert[%d] url=%s 内层断言：\n      - %s", idx, e.spec.Match.URL, strings.Join(diffs, "\n      - ")))
			}
		}
		if c.b.Completed() && !isClosed(c.b.Done) {
			close(c.b.Done)
		}
		return e.spec.MockResponse.Status, bodyToMap(e.spec.MockResponse.Body), int64(e.spec.MockResponse.DelayMS), rec
	}

	// 有候选但都命中满且不容忍 → 意外调用 → 退出码 1
	rec.RespStatus = 500
	rec.ParamErr = "url 匹配但所有命中满的期望项均未设 allow_extra"
	for _, c := range cands {
		c.b.Fatal = fmt.Sprintf("意外调用：%s %s——期望项 %s 已命中满且未设 allow_extra", method, path, expectDesc(c.b, c.e))
	}
	return 500, map[string]any{"code": -2, "error": "unexpected_extra_call"}, 0, rec
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func expectDesc(b *Batch, e *liveExpect) string {
	for i, x := range b.Expects {
		if x == e {
			return fmt.Sprintf("assert[%d] url=%s", i, e.spec.Match.URL)
		}
	}
	return e.spec.Match.URL
}

func bodyToMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if v == nil {
		return map[string]any{}
	}
	return map[string]any{"data": v}
}

// matchURL 三种写法：全等；{xxx} 段通配（匹配任意一段不含 / 的内容）；结尾 *（前缀语义）。
func matchURL(pattern, actual string) bool {
	if pattern == actual {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(actual, strings.TrimSuffix(pattern, "*"))
	}
	if strings.Contains(pattern, "{") {
		ps := strings.Split(strings.Trim(pattern, "/"), "/")
		as := strings.Split(strings.Trim(actual, "/"), "/")
		if len(ps) != len(as) {
			return false
		}
		for i := range ps {
			if strings.HasPrefix(ps[i], "{") && strings.HasSuffix(ps[i], "}") {
				continue
			}
			if ps[i] != as[i] {
				return false
			}
		}
		return true
	}
	return false
}

// matchParams 参数核对：header 写出的 key 存在且值相等（头名不区分大小写）；
// body 部分匹配（写出才验）。返回差异描述（空 = 通过）。
func matchParams(m *testcase.Match, method string, header map[string]string, body any) string {
	var diffs []string
	for k, want := range m.Header {
		var got string
		found := false
		for hk, hv := range header {
			if strings.EqualFold(hk, k) {
				got, found = hv, true
				break
			}
		}
		if !found {
			diffs = append(diffs, fmt.Sprintf("header.%s：期望 %q，实际缺头", k, want))
		} else if got != want {
			diffs = append(diffs, fmt.Sprintf("header.%s：期望 %q，实际 %q", k, want, got))
		}
	}
	if m.Body != nil {
		diffs = append(diffs, asserter.Check(body, m.Body)...)
	}
	return strings.Join(diffs, "\n")
}

// ---------- HTTP 服务器（多端口） ----------

// Server 一组监听端口的 HTTP 服务。所有端口同一 handler（不区分来源端口），仅记录到达端口。
type Server struct {
	Pool  *Pool
	srvs  []*http.Server
	addrs []string
}

func NewServer(pool *Pool, listenAddr []string) *Server {
	return &Server{Pool: pool, addrs: listenAddr}
}

// Start 启动全部监听端口（非阻塞）。
func (s *Server) Start() error {
	for _, addr := range s.addrs {
		listenAddr := normalizeAddr(addr)
		mux := http.NewServeMux()
		mux.HandleFunc("/", s.handler(listenAddr))
		srv := &http.Server{Addr: listenAddr, Handler: mux}
		ln, err := net.Listen("tcp", listenAddr)
		if err != nil {
			s.Stop()
			return fmt.Errorf("监听 %s 失败：%v", listenAddr, err)
		}
		s.srvs = append(s.srvs, srv)
		go func(l net.Listener, srv *http.Server) {
			_ = srv.Serve(l)
		}(ln, srv)
	}
	return nil
}

func (s *Server) Stop() {
	for _, srv := range s.srvs {
		_ = srv.Close()
	}
	s.srvs = nil
}

func normalizeAddr(addr string) string {
	if strings.Contains(addr, ":") {
		return addr
	}
	return "0.0.0.0:" + addr
}

func (s *Server) handler(arrivePort string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := parseBodyOrRaw(r)
		header := map[string]string{}
		for k := range r.Header {
			header[k] = r.Header.Get(k)
		}
		path := r.URL.Path // match.url 全等不含 query string
		method := r.Method

		// 命中判定与应答；delay_ms > 0 时延迟返回（各请求独立不互相阻塞）
		delayStart := time.Now()
		status, respBody, delayMS, rec := s.Pool.HandleRequest(method, path, arrivePort, header, body)
		if delayMS > 0 {
			time.Sleep(time.Duration(delayMS) * time.Millisecond)
		}
		rec.RespDelayMS = time.Since(delayStart).Milliseconds()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(respBody)
	}
}

// parseBodyOrRaw 请求体解析：JSON → 结构（部分匹配需要）；非 JSON → 原文。
func parseBodyOrRaw(r *http.Request) any {
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}

// ---------- 报告访问器（runner 组报告用，不暴露运行态内部结构） ----------

// ExpectURL 第 i 个期望项的 url。
func (b *Batch) ExpectURL(i int) string { return b.Expects[i].spec.Match.URL }

// HitCount 第 i 个期望项命中次数。
func (b *Batch) HitCount(i int) int { return b.Expects[i].hits }

// IsSticky 第 i 个期望项是否 sticky。
func (b *Batch) IsSticky(i int) bool { return b.Expects[i].spec.Sticky }

// IsOptional 第 i 个期望项是否 optional。
func (b *Batch) IsOptional(i int) bool { return b.Expects[i].spec.Optional }

// ExpectCount 期望项个数。
func (b *Batch) ExpectCount() int { return len(b.Expects) }

// IgnoredRecords 全部陌生调用记录（报告 ignored_call 汇总用）。
func (p *Pool) IgnoredRecords() []*CallRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*CallRecord, len(p.ignored))
	copy(out, p.ignored)
	return out
}
