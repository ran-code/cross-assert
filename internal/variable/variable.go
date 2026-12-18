// Package variable：一期任务 6——变量系统。
//
// 四个来源：
//
//	生成型     顶层 var，用例开始生成一次，归属本用例
//	跨用例别名 顶层 var: {name: "{{用例ID.var}}"}
//	提取型     步骤 var: {name: $.header.头名 / $.body.字段}，从本次响应提取
//	匿名即时值  字段里直接 {{uuid}} 等，每次引用即时取值，不进变量表
//
// 错误语义：变量未定义 / 格式串非法 → 退出码 2；JSONPath 提取落空 → 退出码 1（由调用方区分）。
package variable

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Store 一个用例的变量表。
type Store struct {
	vars   map[string]any
	caseID string
	seq    int // {{sequence}} 用例内递增，从 1 开始
}

func NewStore(caseID string) *Store {
	return &Store{vars: map[string]any{}, caseID: caseID}
}

func (s *Store) Set(name string, v any) { s.vars[name] = v }

// Get 取本用例变量（简写 {{orderId}}）。
func (s *Store) Get(name string) (any, bool) {
	v, ok := s.vars[name]
	return v, ok
}

func (s *Store) Snapshot() map[string]any {
	out := map[string]any{}
	for k, v := range s.vars {
		out[k] = v
	}
	return out
}

// 表达式引用：{{xxx}}
var exprRe = regexp.MustCompile(`\{\{([^{}]+)\}\}`)

// 生成表达式名单——这些不是变量引用，是匿名即时值。
var genNames = map[string]bool{
	"uuid": true, "now": true, "date": true,
	"timestamp": true, "timestamp_ms": true,
	"random_int": true, "random_str": true, "sequence": true,
}

// Resolve 从「本用例变量表 + 全局用例结果表」解析 {{...}} 引用。
// knownCases：case 清单里已执行完的用例（跨用例引用只能取这些）。
// 返回 error 属退出码 2 类（变量未定义 / 格式非法）。
type Resolver struct {
	Current  *Store
	Finished map[string]*Store // 用例 ID → 已完成用例的变量表
}

// ReplaceString 对一个字符串做变量替换。
// 整串只有一个 {{...}} → 保留原始类型；多个或混合文本 → 拼接为字符串。
func (r *Resolver) ReplaceString(s string) (any, error) {
	matches := exprRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s, nil
	}
	if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(s) {
		// 整串就是 {{expr}}
		return r.eval(s[matches[0][2]:matches[0][3]])
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		b.WriteString(s[last:m[0]])
		v, err := r.eval(s[m[2]:m[3]])
		if err != nil {
			return nil, err
		}
		b.WriteString(toString(v))
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

// ReplaceValue 递归替换任意 JSON 值里的字符串。
func (r *Resolver) ReplaceValue(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return r.ReplaceString(t)
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			nv, err := r.ReplaceValue(val)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			nv, err := r.ReplaceValue(val)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	}
	return v, nil
}

// eval 求一个表达式：生成表达式或变量引用。
func (r *Resolver) eval(expr string) (any, error) {
	expr = strings.TrimSpace(expr)
	// 生成表达式
	name := expr
	arg := ""
	if i := strings.Index(expr, ":"); i >= 0 {
		name = expr[:i]
		arg = expr[i+1:]
	}
	if genNames[name] {
		return gen(name, arg, r.Current)
	}
	// 变量引用。三种形式：
	//   {{var}}            本用例简写
	//   {{用例ID.var}}     跨用例（用例 ID 不含 [）
	//   {{items[0].id}}    本用例变量的下标/点路径提取
	if dot := strings.Index(expr, "."); dot > 0 && !strings.Contains(expr[:dot], "[") {
		caseID, varName := expr[:dot], expr[dot+1:]
		st, ok := r.Finished[caseID]
		if !ok {
			return nil, fmt.Errorf("跨用例引用的用例不存在或还没执行：%s（{{%s}}）", caseID, expr)
		}
		v, ok := st.Get(varName)
		if !ok {
			return nil, fmt.Errorf("用例 %s 里没有变量 %s（{{%s}}）", caseID, varName, expr)
		}
		return v, nil
	}
	if i := strings.Index(expr, "["); i > 0 {
		// 本用例变量的下标/点路径提取：items[0].id
		varName := expr[:i]
		v, ok := r.Current.Get(varName)
		if !ok {
			return nil, fmt.Errorf("变量未定义：%s（{{%s}}）", varName, expr)
		}
		got, ok := Extract(v, expr[i:])
		if !ok {
			return nil, fmt.Errorf("变量 %s 的路径提取落空：%s", varName, expr)
		}
		return got, nil
	}
	v, ok := r.Current.Get(expr)
	if !ok {
		return nil, fmt.Errorf("变量未定义：%s（本用例 var/提取与生成表达式中均未找到）", expr)
	}
	return v, nil
}

// ExtractSource 提取数据源：$.header / $.body 拆解后的标记（都来自本次调用的响应）。
type ExtractSource string

const (
	SrcRespHeader ExtractSource = "resp_header"
	SrcRespBody   ExtractSource = "resp_body"
)

// SplitExtractPath 校验并拆解步骤 var 提取路径。
// 写法：$.header.头名 / $.body.字段路径 —— 都从本次 sync 调用的**响应**里取，
// 段名显式写出 header/body，不靠约定；剩余部分是点分 JSON 路径（可带 [i] 下标），
// $.body 不带剩余时取整个响应体。
// 返回（数据源，剩余路径，错误）。校验（加载期）与提取（执行期）共用本函数，口径不分叉。
func SplitExtractPath(p string) (ExtractSource, string, error) {
	const guide = "写法：$.header.头名（响应头）/ $.body.字段路径（响应 JSON 体）"
	if !strings.HasPrefix(p, "$.") {
		return "", "", fmt.Errorf("提取路径必须以 $. 开头，实际 %q——%s", p, guide)
	}
	segs := strings.SplitN(strings.TrimPrefix(p, "$."), ".", 2)
	var src ExtractSource
	switch segs[0] {
	case "header":
		src = SrcRespHeader
	case "body":
		src = SrcRespBody
	default:
		return "", "", fmt.Errorf("只支持从响应提取：header（响应头）/ body（响应体），实际 %q——%s", segs[0], guide)
	}
	rest := ""
	if len(segs) == 2 {
		rest = segs[1]
	}
	return src, rest, nil
}

// Extract 沿点路径 + 数组下标从值里取子值。
// path 形如 "[0].id"（配合变量名前缀）或 "orderId"（配合完整对象）。
func Extract(v any, path string) (any, bool) {
	cur := v
	for _, seg := range strings.Split(path, ".") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		// 段内可带下标后缀：items[0] → 先取键再取下标；纯 [0] → 直接下标
		for seg != "" {
			if strings.HasPrefix(seg, "[") {
				end := strings.Index(seg, "]")
				if end < 0 {
					return nil, false
				}
				idx, err := strconv.Atoi(seg[1:end])
				if err != nil {
					return nil, false
				}
				arr, ok := cur.([]any)
				if !ok || idx >= len(arr) {
					return nil, false
				}
				cur = arr[idx]
				seg = seg[end+1:]
				continue
			}
			bracket := strings.Index(seg, "[")
			if bracket > 0 {
				key, rest := seg[:bracket], seg[bracket:]
				m, ok := cur.(map[string]any)
				if !ok {
					return nil, false
				}
				val, present := m[key]
				if !present {
					return nil, false
				}
				cur = val
				seg = rest
				continue
			}
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			val, present := m[seg]
			if !present {
				return nil, false
			}
			cur = val
			seg = ""
		}
	}
	return cur, true
}

// 跨用例引用形态：{{caseID.varName}}——caseID 以字母开头，含字母/数字/连字符/下划线，
// 后接点与变量名；{{items[0].id}}（含 [）不属于跨用例引用。
var caseRefRe = regexp.MustCompile(`\{\{([A-Za-z][A-Za-z0-9_-]*)\.([A-Za-z0-9_]+)\}\}`)

// CaseRefs 提取字符串里全部跨用例引用的用例 ID（去重保序）。
func CaseRefs(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range caseRefRe.FindAllStringSubmatch(s, -1) {
		id := m[1]
		if genNames[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// gen 生成表达式求值。匿名即时值每次引用即时取值。
func gen(name, arg string, st *Store) (any, error) {
	switch name {
	case "uuid":
		if arg != "" && arg != "v4" {
			return nil, fmt.Errorf("{{uuid:%s}} 格式非法（只支持 v4）", arg)
		}
		return uuidV4(), nil
	case "now":
		return formatNow(arg), nil
	case "date":
		if arg != "" {
			return nil, fmt.Errorf("{{date:%s}} 格式非法（date 不带参数，自定义格式用 {{now:格式}}）", arg)
		}
		return time.Now().Format("2006-01-02"), nil
	case "timestamp":
		return time.Now().Unix(), nil
	case "timestamp_ms":
		return time.Now().UnixMilli(), nil
	case "random_int":
		parts := strings.Split(arg, ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("{{random_int:%s}} 格式非法，应为 {{random_int:min:max}}", arg)
		}
		lo, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		hi, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil || lo > hi {
			return nil, fmt.Errorf("{{random_int:%s}} 范围非法", arg)
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(hi-lo+1)))
		return lo + int(n.Int64()), nil
	case "random_str":
		n, err := strconv.Atoi(strings.TrimSpace(arg))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("{{random_str:%s}} 格式非法，应为 {{random_str:长度}}", arg)
		}
		return randomStr(n), nil
	case "sequence":
		if arg != "" {
			return nil, fmt.Errorf("{{sequence:%s}} 格式非法（sequence 不带参数）", arg)
		}
		st.seq++
		return st.seq, nil
	}
	return nil, fmt.Errorf("未知生成表达式 {{%s:%s}}", name, arg)
}

// timeToken 把通用 token 格式转成 Go 布局。
// token：YYYY MM DD HH mm ss SSS（doc「时间格式化 token」）。
func timeToken(fmtStr string) string {
	if fmtStr == "iso" {
		return time.RFC3339
	}
	if fmtStr == "date" {
		return "2006-01-02"
	}
	if fmtStr == "datetime" {
		return "2006-01-02 15:04:05"
	}
	if fmtStr == "" {
		return time.RFC3339 // {{now}} 默认 ISO8601
	}
	r := strings.NewReplacer(
		"SSS", ".000",
		"YYYY", "2006",
		"MM", "01",
		"DD", "02",
		"HH", "15",
		"mm", "04",
		"ss", "05",
	)
	return r.Replace(fmtStr)
}

func formatNow(arg string) string {
	return time.Now().Format(timeToken(arg))
}

func uuidV4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

const randChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomStr(n int) string {
	b := make([]byte, n)
	for i := range b {
		x, _ := rand.Int(rand.Reader, big.NewInt(int64(len(randChars))))
		b[i] = randChars[x.Int64()]
	}
	return string(b)
}

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// ValidateString 静态检查一个字符串里的 {{...}} 引用是否合法（加载期用）。
// knownVarNames：本用例已定义变量名（var + 各步骤提取名）。knownCaseIDs：case 清单全部用例 ID。
// 生成表达式直接合法；{{caseID.var}} 的 caseID 必须在清单里；{{var}}（含 {{items[0].id}} 下标形式）
// 的变量名必须已知。
func ValidateString(s string, knownVarNames map[string]bool, knownCaseIDs map[string]bool) error {
	for _, m := range exprRe.FindAllStringSubmatch(s, -1) {
		expr := strings.TrimSpace(m[1])
		name := expr
		if i := strings.Index(expr, ":"); i >= 0 {
			name = expr[:i]
		}
		if genNames[name] {
			continue
		}
		if i := strings.Index(expr, "["); i > 0 {
			// 本用例变量下标引用：items[0].id → 变量名 items
			varName := expr[:i]
			if !knownVarNames[varName] {
				return fmt.Errorf("变量未定义：%s（{{%s}}）", varName, expr)
			}
			continue
		}
		if dot := strings.Index(expr, "."); dot > 0 {
			caseID := expr[:dot]
			if !knownCaseIDs[caseID] {
				return fmt.Errorf("跨用例引用的用例不在清单中：%s（{{%s}}）", caseID, expr)
			}
			continue
		}
		if !knownVarNames[expr] {
			return fmt.Errorf("变量未定义：%s（{{%s}}）", expr, expr)
		}
	}
	return nil
}

// IsSingleExpr 值是否为单个完整 {{...}} 表达式（替换后保留原始类型的判据）。
func IsSingleExpr(s string) bool {
	m := exprRe.FindStringSubmatchIndex(s)
	return m != nil && m[0] == 0 && m[1] == len(s)
}
