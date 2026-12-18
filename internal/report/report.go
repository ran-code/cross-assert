// Package report：一期任务 15——报告格式（JSON + 文本，还原现场：概览 + 细节自足）。
//
// 报告两层：外层 summary / failure / 文本抬头看结论；case → step → assert +
// snapshot 下钻细节——下游调用（到达端口 + method/url/header/body）、日志行、
// 存储查询与结果原样记录，读报告不需复跑。store 一律不回显 config（连接细节
// 对报告读者没有验证价值，不回显即不泄密；连接环境问题查配置文件与 driver 环境）。
// 开跑前的数据准备在案：run 级 reset 数组记每个 store 执行了什么（file/run 原文、
// 耗时、受影响行数、成功与否）。
package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ran-code/cross-assert/internal/config"
	"github.com/ran-code/cross-assert/internal/version"
)

type Run struct {
	Version     string         `json:"version"` // 产生本报告的工具版本（发布构建注入；本地 dev）
	RunID       string         `json:"run_id"`
	Service     string         `json:"service"`
	StartTime   string         `json:"start_time"`
	EndTime     string         `json:"end_time"`
	Result      string         `json:"result"` // passed / blocked
	ExitCode    int            `json:"exit_code"`
	Summary     Summary        `json:"summary"`
	Reset       []*ResetEntry  `json:"reset,omitempty"`
	Case        []*Case        `json:"case,omitempty"`
	Failure     *Failure       `json:"failure,omitempty"`
	Env         *Env           `json:"env,omitempty"`          // 测试环境快照（连接地址回显、password 打码）
	IgnoredCall []*CallSummary `json:"ignored_call,omitempty"` // 陌生调用汇总（不失败不判定，让人看见背景调用）
	// UnregisteredCase case 目录下存在但未登记进 case 清单的用例文件（本次未执行）。
	// 只提醒不报错——放草稿/暂缓用例是合法场景；记录进报告防止 stdout 被刷走后静默漏跑。
	UnregisteredCase []string `json:"unregistered_case,omitempty"`
}

type Summary struct {
	Total    int `json:"total"`
	Executed int `json:"executed"`
	Passed   int `json:"passed"`
	Blocked  int `json:"blocked"`
}

type ResetEntry struct {
	Store        string   `json:"store"`
	Files        []string `json:"file"`   // reset.file 原文（路径列表，供追溯）
	Run          string   `json:"run"`    // reset.run 原文
	Status       string   `json:"status"` // pass / fail
	DurationMS   int64    `json:"duration_ms"`
	RowsAffected *int64   `json:"rows_affected"`
}

type Case struct {
	ID     string   `json:"id"`
	Name   string   `json:"name,omitempty"`
	Role   string   `json:"role,omitempty"`    // independent（独立）/ dependency（前置依赖，子集重跑带入）
	DepFor []string `json:"dep_for,omitempty"` // role=dependency 时：被哪些指定用例（直接或间接）引用而带入
	Status string   `json:"status"`            // pass / blocked
	Step   []*Step  `json:"step,omitempty"`
}

type Step struct {
	Index      int            `json:"index"`
	Type       string         `json:"type"` // sync / async / assert
	Name       string         `json:"name,omitempty"`
	Detail     string         `json:"detail,omitempty"`     // 步骤内容：请求行 / exec 语句 / 等待的期望项 / 校验对象
	HTTP       *HTTPRecord    `json:"http,omitempty"`       // sync request：请求/响应全文与耗时
	Extracted  map[string]any `json:"extracted,omitempty"`  // 本步提取的变量
	Downstream []*DownCall    `json:"downstream,omitempty"` // async 等待期间的下游调用明细（命中+不符，pass 也留档）
	DurationMS int64          `json:"duration_ms,omitempty"`
	Status     string         `json:"status"` // pass / blocked
	Assert     []*AssertEntry `json:"assert,omitempty"`
	ExtraCall  map[string]int `json:"extra_call,omitempty"`  // 期望项序号 → 额外调用次数（allow_extra，未判失败）
	StickyCall map[string]int `json:"sticky_call,omitempty"` // 期望项序号 → 复用次数（sticky，未判失败）
	Snapshot   *Snapshot      `json:"snapshot,omitempty"`    // 事故现场快照（失败步骤）
}

// HTTPRecord sync request 步骤的完整现场：发出去什么、收到什么、多快。
type HTTPRecord struct {
	Method     string `json:"method"`
	Path       string `json:"path"`
	ReqBody    string `json:"req_body,omitempty"`
	Status     int    `json:"status"`
	RespBody   string `json:"resp_body,omitempty"` // 响应 body 原文（截断后）
	DurationMS int64  `json:"duration_ms"`
}

type AssertEntry struct {
	Source   string   `json:"source"` // response / log / store / downstream
	Status   string   `json:"status"` // pass / fail
	Path     string   `json:"path,omitempty"`
	Expected any      `json:"expected,omitempty"`
	Actual   any      `json:"actual,omitempty"`
	Hint     string   `json:"hint,omitempty"`
	Diff     []string `json:"diff,omitempty"`
}

type Snapshot struct {
	DownstreamCall []*DownCall            `json:"downstream_call,omitempty"`
	Log            []string               `json:"log,omitempty"`
	Store          map[string][]StoreData `json:"store,omitempty"` // store id → 查询与结果（不回显 config）
}

type DownCall struct {
	ArrivePort string            `json:"arrive_port"` // 到达端口（多端口下分得清）
	Method     string            `json:"method"`
	URL        string            `json:"url"`
	Header     map[string]string `json:"header,omitempty"`
	Body       any               `json:"body,omitempty"`
	Matched    bool              `json:"matched"`             // 是否命中期望项
	Which      string            `json:"which,omitempty"`     // 命中的期望项描述
	ParamErr   string            `json:"param_err,omitempty"` // 参数不符差异（未命中）
	RespStatus int               `json:"resp_status"`         // mock 应答（被测服务实际收到什么）
	RespBody   any               `json:"resp_body,omitempty"`
	RespDelay  int64             `json:"resp_delay_ms,omitempty"` // mock 应答 delay_ms
}

type StoreData struct {
	Query string `json:"query"`
	Data  any    `json:"data,omitempty"`
}

type Failure struct {
	CaseID    string `json:"case_id"`
	StepIndex int    `json:"step_index"`
	StepName  string `json:"step_name"`
	Source    string `json:"source"`
	Message   string `json:"message"`
	Category  string `json:"category"` // service / tool
}

// Env 测试环境快照（还原现场的一部分：在哪测的、连的哪些源）。
// config 原样回显，唯独键名为 password 的值显示 ***（字段名精确匹配，无隐式判断）。
type Env struct {
	TargetBaseURL string      `json:"target_base_url"`
	ListenAddr    []string    `json:"listen_addr,omitempty"`
	LogPath       string      `json:"log_path,omitempty"`
	Store         []*EnvStore `json:"store,omitempty"`
}

type EnvStore struct {
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	Driver string         `json:"driver,omitempty"` // 空 = 官方内置类型
	Config map[string]any `json:"config"`
}

type CallSummary struct {
	ArrivePort string `json:"arrive_port"`
	Method     string `json:"method"`
	URL        string `json:"url"`
	Count      int    `json:"count"`
}

func NewRun(service string) *Run {
	return &Run{
		Version:   version.Version,
		RunID:     "run-" + time.Now().Format("20060102-150405"),
		Service:   service,
		StartTime: time.Now().Format("2006-01-02T15:04:05Z07:00"),
	}
}

func (r *Run) AddReset(store string, files []string, run string, durMS int64, rows *int64, ok bool) {
	status := "pass"
	if !ok {
		status = "fail"
	}
	r.Reset = append(r.Reset, &ResetEntry{Store: store, Files: files, Run: run, Status: status, DurationMS: durMS, RowsAffected: rows})
}

// SetEnv 记录测试环境快照（在执行前调用——执行失败的环境信息同样要进报告）。
// store 只收本次运行用到的（用例引用 ∪ 配 reset）；config 复制一份，password → ***。
func (r *Run) SetEnv(cfg *config.Config, storeIDs []string) {
	env := &Env{
		TargetBaseURL: cfg.TargetBaseURL,
		ListenAddr:    cfg.ListenAddr,
		LogPath:       cfg.LogPath,
	}
	kept := map[string]bool{}
	for _, id := range storeIDs {
		kept[id] = true
	}
	for i := range cfg.Store {
		s := &cfg.Store[i]
		if !kept[s.ID] {
			continue
		}
		cc := map[string]any{}
		for k, v := range s.Config {
			if k == "password" {
				v = "***"
			}
			cc[k] = v
		}
		env.Store = append(env.Store, &EnvStore{ID: s.ID, Type: s.Type, Driver: s.Driver, Config: cc})
	}
	r.Env = env
}

func (r *Run) AddCase(id, name string) *Case {
	c := &Case{ID: id, Name: name}
	r.Case = append(r.Case, c)
	return c
}

func (c *Case) AddStep(index int, typ, name string) *Step {
	s := &Step{Index: index, Type: typ, Name: name}
	c.Step = append(c.Step, s)
	return s
}

func (r *Run) IgnoredSummary(recs []struct {
	ArrivePort, Method, URL string
}) {
	seen := map[string]*CallSummary{}
	for _, x := range recs {
		key := x.ArrivePort + "|" + x.Method + "|" + x.URL
		if s, ok := seen[key]; ok {
			s.Count++
		} else {
			s = &CallSummary{ArrivePort: x.ArrivePort, Method: x.Method, URL: x.URL, Count: 1}
			seen[key] = s
		}
	}
	for _, s := range seen {
		r.IgnoredCall = append(r.IgnoredCall, s)
	}
}

// Finish 统计并封口。failedCase 为 nil 表示全部通过。
func (r *Run) Finish(exitCode int, totalCases int) {
	r.EndTime = time.Now().Format("2006-01-02T15:04:05Z07:00")
	r.ExitCode = exitCode
	r.Summary.Total = totalCases
	for _, c := range r.Case {
		r.Summary.Executed++
		if c.Status == "pass" {
			r.Summary.Passed++
		} else {
			r.Summary.Blocked++
		}
	}
	r.Summary.Blocked += totalCases - r.Summary.Executed // 未执行的用例也算 blocked
	if exitCode == 0 {
		r.Result = "passed"
	} else {
		r.Result = "blocked"
	}
}

// WriteFiles 报告落盘：<root>/report/<run_id>.json + .md（目录名单数）。
func (r *Run) WriteFiles(rootDir string) (string, string, error) {
	dir := filepath.Join(rootDir, "report")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	jp := filepath.Join(dir, r.RunID+".json")
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(jp, b, 0o644); err != nil {
		return "", "", err
	}
	mp := filepath.Join(dir, r.RunID+".md")
	if err := os.WriteFile(mp, []byte(RenderMarkdown(r)), 0o644); err != nil {
		return "", "", err
	}
	// latest 固定指针：CI 或脚本用固定路径取最新报告（内容与本次 run-id 文件相同）
	_ = os.WriteFile(filepath.Join(dir, "latest.json"), b, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "latest.md"), []byte(RenderMarkdown(r)), 0o644)
	return jp, mp, nil
}

// mdVal 断言期望/实际的展示格式：字符串原样，结构化值转 JSON（与 request/response 的 JSON 风格统一）。
func mdVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(buf.String())
}

// portOf 到达地址只显端口号（0.0.0.0:18080 → 18080）。
func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i+1:]
	}
	return addr
}

// mdEsc 表格/行内转义：竖线会破 Markdown 表格。
func mdEsc(s string) string {
	return strings.ReplaceAll(s, "|", "\\|")
}

// RenderMarkdown 人类可读报告（Markdown 形态，内容与结构化报告一一对应）：
// 抬头结论（含失败点）→ 环境 → 用例明细 → 事故现场快照 → 陌生调用 → 尾注。
func RenderMarkdown(r *Run) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# 回归测试报告 · %s · %s\n\n", r.Service, r.RunID))
	b.WriteString(fmt.Sprintf("工具版本：%s\n\n", r.Version))

	// 结论：性质 + 退出码；失败点块直接跟在结论后（抬头定位，不用翻明细）
	words := "全部通过"
	if r.ExitCode == 1 {
		words = "被测服务问题"
	} else if r.ExitCode == 2 {
		words = "工具/环境问题"
	}
	b.WriteString(fmt.Sprintf("**%s**（退出码 %d - %s）\n\n", strings.ToUpper(r.Result), r.ExitCode, words))
	if r.Failure != nil {
		b.WriteString(fmt.Sprintf("用例 %d/%d，中断于第 %d 步\n\n", r.Summary.Executed, r.Summary.Total, r.Failure.StepIndex+1))
		cat := "被测服务问题"
		if r.Failure.Category == "tool" {
			cat = "工具/环境问题"
		}
		b.WriteString(fmt.Sprintf("> **失败点**：用例 `%s`｜%s｜来源 `%s`\n", r.Failure.CaseID, cat, r.Failure.Source))
		if r.Failure.StepName != "" {
			b.WriteString(fmt.Sprintf("> 步骤：[%d] %s\n", r.Failure.StepIndex+1, mdEsc(r.Failure.StepName)))
		}
		if r.Failure.Message != "" {
			for _, l := range strings.Split(r.Failure.Message, "\n") {
				b.WriteString(fmt.Sprintf("> 摘要：%s\n", mdEsc(l)))
			}
		}
		b.WriteString("\n")
	} else {
		b.WriteString(fmt.Sprintf("用例 %d/%d 全部通过\n\n", r.Summary.Passed, r.Summary.Total))
	}

	// reset
	if len(r.Reset) > 0 {
		var parts []string
		for _, e := range r.Reset {
			mark := "✓"
			if e.Status != "pass" {
				mark = "✗"
			}
			rows := ""
			if e.RowsAffected != nil {
				rows = fmt.Sprintf("，受影响 %d 行", *e.RowsAffected)
			}
			parts = append(parts, fmt.Sprintf("%s %dms%s", mark, e.DurationMS, rows))
		}
		b.WriteString(fmt.Sprintf("准备：reset %d/%d ✓（%s）\n\n", len(r.Reset), len(r.Reset), strings.Join(parts, " / ")))
	}

	// 环境：在哪测的、连的哪些源（password 一律 ***——字段名精确匹配，无隐式判断）
	if r.Env != nil {
		b.WriteString("## 环境\n\n")
		b.WriteString(fmt.Sprintf("- target：`%s`\n", r.Env.TargetBaseURL))
		if len(r.Env.ListenAddr) > 0 {
			b.WriteString(fmt.Sprintf("- listen：`%s`\n", strings.Join(r.Env.ListenAddr, ",")))
		}
		if r.Env.LogPath != "" {
			b.WriteString(fmt.Sprintf("- log：`%s`\n", r.Env.LogPath))
		}
		if len(r.Env.Store) > 0 {
			b.WriteString("\n| store | 类型 | driver | 配置 |\n|---|---|---|---|\n")
			for _, s := range r.Env.Store {
				kv := make([]string, 0, len(s.Config))
				for k, v := range s.Config {
					kv = append(kv, fmt.Sprintf("%s=%v", k, v))
				}
				sort.Strings(kv)
				drv := "内置"
				if s.Driver != "" {
					drv = "`" + s.Driver + "`"
				}
				b.WriteString(fmt.Sprintf("| %s | %s | %s | `%s` |\n", s.ID, s.Type, drv, mdEsc(strings.Join(kv, " "))))
			}
		}
		b.WriteString("\n")
	}

	if len(r.UnregisteredCase) > 0 {
		b.WriteString(fmt.Sprintf("> ⚠️ 提醒：case 目录下有未登记进清单的用例文件（本次未执行）：%s\n\n", strings.Join(r.UnregisteredCase, "、")))
	}

	// 用例明细：每步骤完整现场——内容、请求/响应全文、耗时、提取变量、断言逐项、下游调用逐次
	b.WriteString("## 用例明细\n\n")
	for _, c := range r.Case {
		mark := "✅"
		if c.Status != "pass" {
			mark = "🚫"
		}
		name := ""
		if c.Name != "" {
			name = " · " + c.Name
		}
		if c.Role == "dependency" {
			name += fmt.Sprintf("（前置依赖：为 %s 带入）", strings.Join(c.DepFor, "、"))
		}
		b.WriteString(fmt.Sprintf("### %s %s%s\n\n", mark, c.ID, name))
		for _, s := range c.Step {
			sm := "✓"
			if s.Status != "pass" {
				sm = "✗"
			}
			dur := ""
			if s.DurationMS > 0 {
				dur = fmt.Sprintf(" · %dms", s.DurationMS)
			}
			b.WriteString(fmt.Sprintf("**[%d] %s** · %s · %s%s\n\n", s.Index+1, mdEsc(s.Name), s.Type, sm, dur))
			if s.Detail != "" {
				b.WriteString(fmt.Sprintf("- 内容：%s\n", mdEsc(s.Detail)))
			}
			if s.HTTP != nil {
				b.WriteString(fmt.Sprintf("- 请求：`%s %s`\n", s.HTTP.Method, s.HTTP.Path))
				if s.HTTP.ReqBody != "" {
					b.WriteString(fmt.Sprintf("  - body：`%s`\n", mdEsc(s.HTTP.ReqBody)))
				}
				b.WriteString(fmt.Sprintf("- 响应：%d · %dms\n", s.HTTP.Status, s.HTTP.DurationMS))
				if rb := strings.TrimSpace(s.HTTP.RespBody); rb != "" {
					b.WriteString(fmt.Sprintf("  - body：`%s`\n", mdEsc(rb)))
				}
			}
			if len(s.Extracted) > 0 {
				var kvs []string
				for k, v := range s.Extracted {
					kvs = append(kvs, fmt.Sprintf("%s=%v", k, v))
				}
				sort.Strings(kvs)
				b.WriteString(fmt.Sprintf("- 提取变量：%s\n", mdEsc(strings.Join(kvs, "、"))))
			}
			if len(s.Downstream) > 0 {
				b.WriteString("- 下游调用：\n")
				for _, d := range s.Downstream {
					line := fmt.Sprintf("  - `%s %s`（到达 %s）", d.Method, d.URL, portOf(d.ArrivePort))
					if d.Matched {
						line += fmt.Sprintf(" → 命中 %s，mock 应答 %d", mdEsc(d.Which), d.RespStatus)
						if d.RespDelay > 0 {
							line += fmt.Sprintf("（delay %dms）", d.RespDelay)
						}
					} else if d.ParamErr != "" {
						line += fmt.Sprintf(" → **参数不符**，mock 应答 %d：%s", d.RespStatus, mdEsc(d.ParamErr))
					} else {
						line += fmt.Sprintf(" → mock 应答 %d", d.RespStatus)
					}
					b.WriteString(line + "\n")
					if d.Body != nil {
						b.WriteString(fmt.Sprintf("    - 收到 body：`%v`\n", d.Body))
					}
					if d.RespBody != nil {
						b.WriteString(fmt.Sprintf("    - 应答 body：`%v`\n", d.RespBody))
					}
				}
			}
			// 断言逐项：pass 列依据（Hint/期望实际），fail 列差异
			if len(s.Assert) > 0 {
				var lines []string
				for _, a := range s.Assert {
					am := "✓"
					if a.Status != "pass" {
						am = "✗"
					}
					l := fmt.Sprintf("  - %s %s", am, a.Source)
					if a.Path != "" {
						l += " " + a.Path
					}
					if a.Expected != nil {
						l += fmt.Sprintf("（期望: %s，实际: %s）", mdVal(a.Expected), mdVal(a.Actual))
					}
					if a.Hint != "" {
						l += "：" + mdEsc(a.Hint)
					}
					lines = append(lines, l)
					for _, d := range a.Diff {
						lines = append(lines, fmt.Sprintf("    - %s", mdEsc(d)))
					}
				}
				b.WriteString("- 断言：\n")
				for _, l := range lines {
					b.WriteString(l + "\n")
				}
			}
			for k, v := range s.ExtraCall {
				b.WriteString(fmt.Sprintf("- 额外重复调用：期望项%s 多收 %d 次（allow_extra，未判失败）\n", k, v))
			}
			for k, v := range s.StickyCall {
				b.WriteString(fmt.Sprintf("- 粘滞复用：期望项%s 复用 %d 次（未判失败）\n", k, v))
			}
			b.WriteString("\n")
		}
	}

	// 事故现场快照（失败步骤）
	if r.Failure != nil {
		if c := r.findCase(r.Failure.CaseID); c != nil {
			if s := c.step(r.Failure.StepIndex); s != nil && s.Snapshot != nil {
				b.WriteString(fmt.Sprintf("## 事故现场快照（%s / %s）\n\n", r.Failure.CaseID, mdEsc(r.Failure.StepName)))
				sn := s.Snapshot
				for _, d := range sn.DownstreamCall {
					b.WriteString(fmt.Sprintf("- 下游：`%s %s`（到达端口 %s）\n", d.Method, d.URL, d.ArrivePort))
					if d.Body != nil {
						b.WriteString(fmt.Sprintf("  - body：`%v`\n", d.Body))
					}
				}
				if len(sn.Log) > 0 {
					b.WriteString(fmt.Sprintf("- 日志：%s\n", mdEsc(strings.Join(sn.Log, " / "))))
				}
				if len(sn.Store) > 0 {
					b.WriteString("- 存储：\n")
					for id, qs := range sn.Store {
						for _, q := range qs {
							b.WriteString(fmt.Sprintf("  - %s：`%s` → `%v`\n", id, mdEsc(q.Query), q.Data))
						}
					}
				}
				b.WriteString("\n")
			}
		}
	}

	if len(r.IgnoredCall) > 0 {
		b.WriteString("## 陌生调用（只记录不判定）\n\n| 方法 | URL | 到达端口 | 次数 |\n|---|---|---|---|\n")
		for _, x := range r.IgnoredCall {
			b.WriteString(fmt.Sprintf("| %s | `%s` | %s | %d |\n", x.Method, mdEsc(x.URL), portOf(x.ArrivePort), x.Count))
		}
		b.WriteString("\n")
	}
	if r.ExitCode != 0 {
		b.WriteString("> 请人工介入。后续步骤和用例未执行。\n\n")
	}
	b.WriteString("> 本工具只保证\"测试数据可信前提下功能行为无误\"，不保证性能/并发/安全。\n")
	return b.String()
}

func (r *Run) findCase(id string) *Case {
	for _, c := range r.Case {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func (c *Case) step(idx int) *Step {
	for _, s := range c.Step {
		if s.Index == idx {
			return s
		}
	}
	return nil
}
