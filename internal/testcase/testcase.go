// Package testcase：一期任务 2——用例加载与校验。
//
// 用例字段规范与三种步骤定义：
//   - 用例 id 必填且唯一（跨用例引用依据）
//   - step 三原语：sync / async / assert，每步只写一个原语键
//   - sync：request / exec 二选一且必有其一；exec 禁配 var 与 response 断言
//   - async：assert 至少一项；sticky 只能是同 match 最后一项；每个 async 必须有前置 sync（then 内嵌看 then 这层）
//   - body 字符串/块标量：加载期按 JSON 解析（失败退出码 2）；解析后与 YAML 结构走同一套匹配语义
//   - then 递归：同三种原语，可嵌套
package testcase

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ran-code/cross-assert/internal/asserter"
	"github.com/ran-code/cross-assert/internal/variable"

	"gopkg.in/yaml.v3"
)

// Case 一条用例。
type Case struct {
	ID    string
	Name  string
	Var   map[string]string // 生成型 / 跨用例别名（表达式原文）
	Steps []Step
	Path  string // 相对根目录
}

// Step 一个步骤。Kind ∈ sync/async/assert。
type Step struct {
	Kind    string
	Name    string
	DelayMS *int // 步骤级 delay_ms 覆盖（nil = 未设）

	// sync
	Request   *Request
	Exec      *Exec
	Var       map[string]string // 提取型（仅 request 形态）
	TimeoutMS *int              // 仅 request 形态
	Assert    *AssertBlock      // sync / assert 步骤的断言块

	// async
	Async *Async
}

type Request struct {
	Method string
	Path   string
	Header map[string]string
	Body   any
}

type Exec struct {
	Store string
	Run   string
}

type Async struct {
	TimeoutMS *int
	Expect    []Expect
	Then      []Step // 递归
}

type Expect struct {
	Match        *Match
	AllowExtra   bool
	Sticky       bool
	Optional     bool
	Assert       *AssertBlock // 内层断言，命中时刻执行
	MockResponse *MockResponse
}

type Match struct {
	URL    string
	Method string
	Header map[string]string
	Body   any
}

type MockResponse struct {
	Status  int
	Body    any
	DelayMS int
}

// AssertBlock 三源断言块：response / log / store。
type AssertBlock struct {
	Response   *ResponseAssert
	Log        *LogAssert
	StoreCheck []StoreCheck
}

type ResponseAssert struct {
	Status *int
	Header map[string]string
	Body   any
}

type LogAssert struct {
	Require  []string
	Forbid   []string
	Sequence []string
	Info     []string
	WaitMS   int
}

type StoreCheck struct {
	Store  string
	Query  string
	Expect any
}

// LoadError 加载期错误集合。
type LoadError struct {
	Errors []string
}

func (e *LoadError) Error() string {
	s := "用例加载失败（退出码 2）：\n"
	for _, msg := range e.Errors {
		s += "  - " + msg + "\n"
	}
	return s
}

func (e *LoadError) add(format string, args ...any) {
	e.Errors = append(e.Errors, fmt.Sprintf(format, args...))
}

// LoadCases 按 case 清单顺序加载全部用例。
// 返回用例列表（顺序即执行顺序）与错误。单文件错误也进 LoadError 统一拒绝开始。
func LoadCases(serviceDir string, caseFiles []string) ([]*Case, *LoadError) {
	le := &LoadError{}
	var cases []*Case
	seen := map[string]bool{}
	for _, f := range caseFiles {
		c, err := loadOne(filepath.Join(serviceDir, f))
		if err != nil {
			le.add("%s：%v", f, err)
			continue
		}
		if problems := validateExpectPlaceholders(c); len(problems) > 0 {
			for _, p := range problems {
				le.add("%s：%s", f, p)
			}
			continue
		}
		c.Path = f
		if seen[c.ID] {
			le.add("用例 id 重复：%s（%s）", c.ID, f)
			continue
		}
		seen[c.ID] = true
		cases = append(cases, c)
	}
	if len(cases) == 0 && len(le.Errors) == 0 {
		le.add("case 清单为空")
	}
	if len(le.Errors) > 0 {
		return nil, le
	}
	return cases, nil
}

func loadOne(path string) (*Case, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw := map[string]any{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		if bytes.Contains(data, []byte("<<regex|")) || bytes.Contains(data, []byte("<<reg|")) {
			return nil, fmt.Errorf("YAML 解析失败：%v（正则占位符不要加双引号：去掉引号按标准正则写，或用单引号）", err)
		}
		return nil, fmt.Errorf("YAML 解析失败：%v", err)
	}
	if err := checkKeys(raw, []string{"id", "name", "var", "step"}, "顶层"); err != nil {
		return nil, err
	}
	c := &Case{Var: map[string]string{}}
	c.ID, _ = raw["id"].(string)
	if c.ID == "" {
		return nil, fmt.Errorf("缺 id（必填，跨用例引用前缀）")
	}
	c.Name, _ = raw["name"].(string)
	if v, ok := raw["var"].(map[string]any); ok {
		for k, expr := range v {
			s, ok := expr.(string)
			if !ok {
				return nil, fmt.Errorf("var.%s 必须是字符串表达式，实际 %v", k, expr)
			}
			c.Var[k] = s
		}
	}
	steps, err := parseSteps(raw["step"], c.ID, "顶层")
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("step 必填且非空")
	}
	c.Steps = steps
	if err := validateSteps(steps, c.ID, "顶层"); err != nil {
		return nil, err
	}
	return c, nil
}

// parseSteps 解析步骤数组：每项是单键 map（sync/async/assert）。
// checkKeys 内容层未知键检查——用例是写给工具执行的程序，键写错被静默忽略 = 断言假绿。
// config 宽松（用户自留地）、用例严格（每个键都有含义），错了必须炸出来。
func checkKeys(m map[string]any, legal []string, where string) error {
	for k := range m {
		ok := false
		for _, l := range legal {
			if k == l {
				ok = true
				break
			}
		}
		if ok {
			continue
		}
		// 常见拼错提示：单复数差异（asserts → assert）
		hint := ""
		trim := strings.TrimSuffix(k, "s")
		for _, l := range legal {
			if trim == l || k+"s" == l {
				hint = fmt.Sprintf("（是否想要 %q？）", l)
				break
			}
		}
		return fmt.Errorf("%s：未知键 %q%s（该位置合法键：%s）", where, k, hint, strings.Join(legal, "、"))
	}
	return nil
}

func parseSteps(v any, caseID, where string) ([]Step, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s step 必须是数组", where)
	}
	var out []Step
	for i, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s 步骤 %d 必须是对象", where, i+1)
		}
		// 恰一个原语键
		kind := ""
		for _, k := range []string{"sync", "async", "assert"} {
			if _, ok := m[k]; ok {
				if kind != "" {
					return nil, fmt.Errorf("%s 步骤 %d：多个原语键（%s、%s）——一步一个动作", where, i+1, kind, k)
				}
				kind = k
			}
		}
		if kind == "" {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			return nil, fmt.Errorf("%s 步骤 %d：缺原语键（sync/async/assert 之一），实际键 %v", where, i+1, keys)
		}
		// 原语键外的键都算字段错误
		for k := range m {
			if k != kind {
				return nil, fmt.Errorf("%s 步骤 %d：未知键 %q（原语 %s 下不认识）", where, i+1, k, kind)
			}
		}
		// 三种原语的值都可写成单个步骤体（对象），也可写成步骤体列表——
		// 连续的同原语步骤收进一个原语项，每个 item 与单独写一条完全等价：
		// 展平为独立步骤，step 列表的书写顺序即执行顺序，后续执行/报告逻辑不变。
		if items, isList := m[kind].([]any); isList {
			if len(items) == 0 {
				return nil, fmt.Errorf("%s 步骤 %d：%s 列表不能为空", where, i+1, kind)
			}
			for j, item := range items {
				body, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%s 步骤 %d %s 第 %d 项必须是对象", where, i+1, kind, j+1)
				}
				st, err := parseStepBody(kind, body, caseID, fmt.Sprintf("%s 步骤 %d %s 第 %d 项", where, i+1, kind, j+1))
				if err != nil {
					return nil, err
				}
				out = append(out, *st)
			}
			continue
		}
		body, ok := m[kind].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s 步骤 %d：原语 %s 下必须是对象或对象列表", where, i+1, kind)
		}
		st, err := parseStepBody(kind, body, caseID, fmt.Sprintf("%s 步骤 %d", where, i+1))
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, nil
}

func parseStepBody(kind string, body map[string]any, caseID, where string) (*Step, error) {
	legal := map[string][]string{
		"sync":   {"name", "delay_ms", "request", "exec", "var", "timeout_ms", "assert"},
		"async":  {"name", "delay_ms", "timeout_ms", "assert", "then"},
		"assert": {"name", "delay_ms", "log", "store"},
	}[kind]
	if err := checkKeys(body, legal, where); err != nil {
		return nil, err
	}
	st := &Step{Kind: kind}
	st.Name, _ = body["name"].(string)
	if v, ok := body["delay_ms"]; ok {
		n, ok := toInt(v)
		if !ok {
			return nil, fmt.Errorf("%s delay_ms 必须是整数", where)
		}
		st.DelayMS = &n
	}
	switch kind {
	case "sync":
		reqRaw, hasReq := body["request"]
		execRaw, hasExec := body["exec"]
		if hasReq == hasExec {
			return nil, fmt.Errorf("%s：request / exec 二选一且必有其一", where)
		}
		if hasReq {
			m, ok := reqRaw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s request 必须是对象", where)
			}
			if err := checkKeys(m, []string{"method", "path", "header", "body"}, where+" request"); err != nil {
				return nil, err
			}
			var err error
			r := &Request{}
			r.Method, _ = m["method"].(string)
			r.Path, _ = m["path"].(string)
			if r.Method == "" || r.Path == "" {
				return nil, fmt.Errorf("%s：request 的 method 与 path 必填", where)
			}
			if h, ok := m["header"].(map[string]any); ok {
				r.Header, err = strMap(h, where, "request.header")
				if err != nil {
					return nil, err
				}
			}
			b, err := parseBody(m["body"], where, "request.body")
			if err != nil {
				return nil, err
			}
			r.Body = b
			st.Request = r
			if v, ok := body["var"].(map[string]any); ok {
				st.Var = map[string]string{}
				for k, p := range v {
					ps, ok := p.(string)
					if !ok {
						return nil, fmt.Errorf("%s var.%s 必须是提取路径字符串", where, k)
					}
					// 加载期校验提取路径格式（来源.部位显式写全）；字段存在性运行时才可知，落空退出码 1
					if _, _, err := variable.SplitExtractPath(ps); err != nil {
						return nil, fmt.Errorf("%s var.%s：%v", where, k, err)
					}
					st.Var[k] = ps
				}
			}
			if v, ok := body["timeout_ms"]; ok {
				n, ok := toInt(v)
				if !ok {
					return nil, fmt.Errorf("%s timeout_ms 必须是整数", where)
				}
				st.TimeoutMS = &n
			}
		}
		if hasExec {
			m, ok := execRaw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s exec 必须是对象", where)
			}
			e := &Exec{}
			if err := checkKeys(m, []string{"id", "run"}, where+" exec"); err != nil {
				return nil, err
			}
			e.Store, _ = m["id"].(string)
			e.Run, _ = m["run"].(string)
			if e.Store == "" || e.Run == "" {
				return nil, fmt.Errorf("%s：exec 的 id 与 run 必填", where)
			}
			st.Exec = e
			// exec 禁配 var 与 response 断言
			if _, ok := body["var"]; ok {
				return nil, fmt.Errorf("%s：exec 形态无响应，禁配 var", where)
			}
			if _, ok := body["timeout_ms"]; ok {
				return nil, fmt.Errorf("%s：exec 走 driver_timeout_ms，禁配 timeout_ms", where)
			}
		}
		if a, ok := body["assert"]; ok {
			ab, err := parseAssert(a, where)
			if err != nil {
				return nil, err
			}
			if st.Exec != nil && ab.Response != nil {
				return nil, fmt.Errorf("%s：exec 形态无响应，禁配 response 断言", where)
			}
			st.Assert = ab
		}
	case "async":
		a := &Async{}
		if v, ok := body["timeout_ms"]; ok {
			n, ok := toInt(v)
			if !ok {
				return nil, fmt.Errorf("%s timeout_ms 必须是整数", where)
			}
			a.TimeoutMS = &n
		}
		expRaw, ok := body["assert"].([]any)
		if !ok || len(expRaw) == 0 {
			return nil, fmt.Errorf("%s：async.assert 必填且至少一项", where)
		}
		for i, e := range expRaw {
			exp, err := parseExpect(e, fmt.Sprintf("%s assert[%d]", where, i))
			if err != nil {
				return nil, err
			}
			a.Expect = append(a.Expect, *exp)
		}
		if err := validateSticky(a.Expect, where); err != nil {
			return nil, err
		}
		if v, ok := body["then"]; ok {
			thenSteps, err := parseSteps(v, caseID, where+".then")
			if err != nil {
				return nil, err
			}
			if err := validateSteps(thenSteps, caseID, where+".then"); err != nil {
				return nil, err
			}
			a.Then = thenSteps
		}
		st.Async = a
	case "assert":
		// assert 原语步骤体本身即断言块（log / store 直接写在步骤体里，无中间层）
		assertBody := map[string]any{}
		for _, k := range []string{"log", "store"} {
			if v, ok := body[k]; ok {
				assertBody[k] = v
			}
		}
		if len(assertBody) == 0 {
			return nil, fmt.Errorf("%s：assert 块为空（log / store 至少一项）", where)
		}
		ab, err := parseAssert(assertBody, where)
		if err != nil {
			return nil, err
		}
		if ab.Response != nil {
			return nil, fmt.Errorf("%s：assert 步骤无响应，禁配 response 断言", where)
		}
		st.Assert = ab
	}
	return st, nil
}

func parseExpect(v any, where string) (*Expect, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s 必须是对象", where)
	}
	exp := &Expect{}
	if err := checkKeys(m, []string{"match", "allow_extra", "sticky", "optional", "assert", "mock_response"}, where); err != nil {
		return nil, err
	}
	mm, ok := m["match"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s：match 必填", where)
	}
	mt := &Match{}
	var err error
	if err := checkKeys(mm, []string{"url", "method", "header", "body"}, where+" match"); err != nil {
		return nil, err
	}
	mt.URL, _ = mm["url"].(string)
	if mt.URL == "" {
		return nil, fmt.Errorf("%s：match.url 必填", where)
	}
	if err := validateURLPattern(mt.URL); err != nil {
		return nil, fmt.Errorf("%s：match.url %v", where, err)
	}
	mt.Method, _ = mm["method"].(string)
	if h, ok := mm["header"].(map[string]any); ok {
		mt.Header, err = strMap(h, where, "match.header")
		if err != nil {
			return nil, err
		}
	}
	b, err2 := parseBody(mm["body"], where, "match.body")
	if err2 != nil {
		return nil, err2
	}
	if err != nil {
		return nil, err
	}
	mt.Body = b
	exp.Match = mt
	exp.AllowExtra, _ = m["allow_extra"].(bool)
	exp.Sticky, _ = m["sticky"].(bool)
	exp.Optional, _ = m["optional"].(bool)
	if a, ok := m["assert"]; ok {
		ab, err := parseAssert(a, where)
		if err != nil {
			return nil, err
		}
		if ab.Response != nil {
			return nil, fmt.Errorf("%s：assert.assert 无响应可验，禁配 response", where)
		}
		exp.Assert = ab
	}
	mr, ok := m["mock_response"].(map[string]any)
	if ok {
		if err := checkKeys(mr, []string{"status", "body", "delay_ms"}, where+" mock_response"); err != nil {
			return nil, err
		}
	}
	if !ok {
		return nil, fmt.Errorf("%s：mock_response 必填", where)
	}
	mresp := &MockResponse{}
	mresp.Status, ok = toInt(mr["status"])
	if !ok || mresp.Status == 0 {
		return nil, fmt.Errorf("%s：mock_response.status 必填（整数）", where)
	}
	b, err3 := parseBody(mr["body"], where, "mock_response.body")
	if err3 != nil {
		return nil, err3
	}
	mresp.Body = b
	if v, ok := mr["delay_ms"]; ok {
		n, ok := toInt(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("%s：mock_response.delay_ms 必须是非负整数", where)
		}
		mresp.DelayMS = n
	}
	exp.MockResponse = mresp
	return exp, nil
}

// validateExpectPlaceholders 加载期校验校验占位符（`<<名称|格式>>`）：
// 合法位置 = 断言期望值（response.body / store.assert，含 async 内层断言）；
// match.body 与 mock_response.body 是构造请求/应答不是断言，出现 `<<` 直接报
// （写了现在会静默落到字面量比较，跑到断言才给误导性差异，提前到加载期）。
func validateExpectPlaceholders(c *Case) []string {
	var problems []string
	checkBlock := func(where string, ab *AssertBlock) {
		if ab == nil {
			return
		}
		if ab.Response != nil {
			for _, p := range asserter.ValidateExpectValue(ab.Response.Body) {
				problems = append(problems, fmt.Sprintf("%s response.body：%s", where, p))
			}
		}
		for i := range ab.StoreCheck {
			for _, p := range asserter.ValidateExpectValue(ab.StoreCheck[i].Expect) {
				problems = append(problems, fmt.Sprintf("%s store[%d].assert：%s", where, i, p))
			}
		}
	}
	var walk func(where string, steps []Step)
	walk = func(where string, steps []Step) {
		for i := range steps {
			st := &steps[i]
			stepWhere := fmt.Sprintf("%s 步骤 %d", where, i+1)
			checkBlock(stepWhere, st.Assert)
			if st.Async != nil {
				for j := range st.Async.Expect {
					for _, p := range asserter.ValidateExpectValue(st.Async.Expect[j].Match.Body) {
						problems = append(problems, fmt.Sprintf("%s assert[%d].match.body：出现校验占位符（%s）——match 是构造请求不是断言，占位符不支持", stepWhere, j, p))
					}
					for _, p := range asserter.ValidateExpectValue(st.Async.Expect[j].MockResponse.Body) {
						problems = append(problems, fmt.Sprintf("%s assert[%d].mock_response.body：出现校验占位符（%s）——mock_response 是构造应答不是断言，占位符不支持", stepWhere, j, p))
					}
					checkBlock(fmt.Sprintf("%s assert[%d]", stepWhere, j), st.Async.Expect[j].Assert)
				}
				walk(stepWhere+"（then）", st.Async.Then)
			}
		}
	}
	walk("用例 "+c.ID, c.Steps)
	return problems
}

// validateSticky：sticky 只能是同 match 最后一项——其后不得再有同 match 的项。
func validateSticky(expects []Expect, where string) error {
	for i := range expects {
		if !expects[i].Sticky {
			continue
		}
		for j := i + 1; j < len(expects); j++ {
			if matchEqual(expects[i].Match, expects[j].Match) {
				return fmt.Errorf("%s：assert[%d] 是 sticky，必须是同 match 的最后一项（其后还有 assert[%d] 同 match）——把 sticky 项挪到同 match 的最后", where, i, j)
			}
		}
	}
	return nil
}

func matchEqual(a, b *Match) bool {
	if a.URL != b.URL || a.Method != b.Method {
		return false
	}
	if !strMapEqual(a.Header, b.Header) {
		return false
	}
	return fmt.Sprint(a.Body) == fmt.Sprint(b.Body)
}

// validateURLPattern：{xxx} 段通配 + 结尾 * 前缀通配；* 只允许一个且必须在结尾。
func validateURLPattern(url string) error {
	if strings.Count(url, "*") > 1 {
		return fmt.Errorf("通配符 * 只允许一个")
	}
	if i := strings.Index(url, "*"); i >= 0 && i != len(url)-1 {
		return fmt.Errorf("通配符 * 只能在结尾（前缀语义）")
	}
	return nil
}

func parseAssert(v any, where string) (*AssertBlock, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s assert 必须是对象", where)
	}
	if err := checkKeys(m, []string{"response", "log", "store"}, where+" assert"); err != nil {
		return nil, err
	}
	ab := &AssertBlock{}
	if r, ok := m["response"].(map[string]any); ok {
		if err := checkKeys(r, []string{"status", "header", "body"}, where+" assert.response"); err != nil {
			return nil, err
		}
		ra := &ResponseAssert{}
		var err error
		if s, ok := r["status"]; ok {
			n, ok := toInt(s)
			if !ok {
				return nil, fmt.Errorf("%s assert.response.status 必须是整数", where)
			}
			ra.Status = &n
		}
		if h, ok := r["header"].(map[string]any); ok {
			ra.Header, err = strMap(h, where, "assert.response.header")
			if err != nil {
				return nil, err
			}
		}
		b, err2 := parseBody(r["body"], where, "assert.response.body")
		if err2 != nil {
			return nil, err2
		}
		ra.Body = b
		ab.Response = ra
	}
	if l, ok := m["log"].(map[string]any); ok {
		if err := checkKeys(l, []string{"require", "forbid", "sequence", "info", "wait_ms"}, where+" assert.log"); err != nil {
			return nil, err
		}
		la := &LogAssert{}
		la.Require = strSlice(l["require"])
		la.Forbid = strSlice(l["forbid"])
		la.Sequence = strSlice(l["sequence"])
		la.Info = strSlice(l["info"])
		if n, ok := toInt(l["wait_ms"]); ok {
			la.WaitMS = n
		}
		if la.Require == nil && la.Forbid == nil && la.Sequence == nil && la.Info == nil {
			return nil, fmt.Errorf("%s assert.log 为空（require/forbid/sequence/info 至少一项）", where)
		}
		ab.Log = la
	}
	if sc, ok := m["store"].([]any); ok {
		for i, item := range sc {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s assert.store[%d] 必须是对象", where, i)
			}
			if err := checkKeys(m, []string{"id", "query", "assert"}, fmt.Sprintf("%s assert.store[%d]", where, i)); err != nil {
				return nil, err
			}
			sc := StoreCheck{}
			sc.Store, _ = m["id"].(string)
			sc.Query, _ = m["query"].(string)
			if sc.Store == "" || sc.Query == "" {
				return nil, fmt.Errorf("%s assert.store[%d]：id 与 query 必填", where, i)
			}
			if _, ok := m["assert"]; !ok {
				return nil, fmt.Errorf("%s assert.store[%d]：assert 必填", where, i)
			}
			b, err := parseBody(m["assert"], where, "store.assert")
			if err != nil {
				return nil, err
			}
			sc.Expect = b
			ab.StoreCheck = append(ab.StoreCheck, sc)
		}
	}
	if ab.Empty() {
		return nil, fmt.Errorf("%s assert 块为空（response/log/store 至少一项）", where)
	}
	return ab, nil
}

// parseBody：body / store.assert / mock_response.body 三处通用——
// 字符串/块标量按 JSON 解析（加载期拦住非法 JSON），解析后与 YAML 结构走同一套语义。
func parseBody(v any, where, field string) (any, error) {
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return nil, fmt.Errorf("%s %s 是字符串形式，须为合法 JSON：%v", where, field, err)
		}
		return parsed, nil
	}
	return v, nil
}

// validateSteps：每个 async 必须有前置 sync——同层步骤列表里它之前必须有 sync（then 内嵌看 then 这层）。
func validateSteps(steps []Step, caseID, where string) error {
	hasSync := false
	for i := range steps {
		switch steps[i].Kind {
		case "sync":
			hasSync = true
		case "async":
			if !hasSync {
				return fmt.Errorf("%s 步骤 %d（async %s）：无前置 sync——每个 async 必须由同层它之前的 sync 触发（把发起调用的 sync 写在它前面）", where, i+1, stepName(&steps[i]))
			}
		}
	}
	return nil
}

func stepName(st *Step) string {
	if st.Name != "" {
		return st.Name
	}
	return st.Kind
}

func strMap(m map[string]any, where, field string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s %s.%s 必须是字符串，实际 %v", where, field, k, v)
		}
		out[k] = s
	}
	return out, nil
}

func strMapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func strSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, it := range arr {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

func (ab *AssertBlock) Empty() bool {
	return ab.Response == nil && ab.Log == nil && len(ab.StoreCheck) == 0
}
