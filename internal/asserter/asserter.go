// Package asserter：一期任务 11——断言引擎。
//
// 匹配规则（定稿）：
//
//	默认部分匹配：写出来的字段都对比，未列出的忽略；无 mode 开关。
//	类型敏感：数字比数字、字符串比字符串；null ≠ 缺字段。
//	占位符 10 个：any / regex(reg) / int / num / in / nonempty / uuid / date / datetime / iso。
//	数组包含 + 一一对应（同一实际元素只消费一次）。
//	字面空集 [] / {} = 严格相等。
//	嵌套字段：expect 键名可带点路径与数组下标（如 "data.taskId"、"items[0].id"）。
package asserter

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Check 比对 actual 与 expect，返回差异描述列表（空 = 通过）。
// expect 中的 {{var}} 应已由调用方替换完毕。
func Check(actual, expect any) []string {
	var diffs []string
	checkValue("$", actual, expect, &diffs)
	return diffs
}

func checkValue(path string, actual, expect any, diffs *[]string) {
	if ph, ok := parsePlaceholder(expect); ok {
		if msg := checkPlaceholder(path, actual, ph); msg != "" {
			*diffs = append(*diffs, msg)
		}
		return
	}
	switch e := expect.(type) {
	case map[string]any:
		checkMap(path, actual, e, diffs)
	case []any:
		checkArray(path, actual, e, diffs)
	default:
		checkScalar(path, actual, expect, diffs)
	}
}

// checkMap：期望对象——字面空集 = 实际必须是空对象；否则逐键比对（写出才验）。
// 键名可带点路径与下标，先展开。
func checkMap(path string, actual any, expect map[string]any, diffs *[]string) {
	if len(expect) == 0 {
		am, ok := actual.(map[string]any)
		if !ok || len(am) != 0 {
			*diffs = append(*diffs, fmt.Sprintf("%s：期望空对象 {}，实际 %s", path, render(actual)))
		}
		return
	}
	expanded := expandKeys(expect)
	am, ok := actual.(map[string]any)
	if !ok {
		*diffs = append(*diffs, fmt.Sprintf("%s：期望对象，实际 %s", path, render(actual)))
		return
	}
	for _, seg := range expanded {
		key := seg.full
		val, present := lookup(am, seg)
		if !present {
			// null ≠ 缺字段：期望写了这个键，实际没有就是差异
			if isNull(seg.value) {
				// 期望显式 null：缺字段也不行（发了 null 和没发是两回事）
				*diffs = append(*diffs, fmt.Sprintf("%s.%s：期望 null，实际缺字段", path, key))
			} else {
				*diffs = append(*diffs, fmt.Sprintf("%s.%s：实际缺字段，期望 %s", path, key, render(seg.value)))
			}
			continue
		}
		checkValue(fmt.Sprintf("%s.%s", path, key), val, seg.value, diffs)
	}
}

type seg struct {
	full  string // 原始键
	segs  []pathSeg
	value any
}

type pathSeg struct {
	key     string
	index   int
	isIndex bool
}

var keySegRe = regexp.MustCompile(`([^.\[\]]+)|\[(\d+)\]`)

func parseKeyPath(k string) []pathSeg {
	var out []pathSeg
	for _, m := range keySegRe.FindAllStringSubmatch(k, -1) {
		if m[1] != "" {
			out = append(out, pathSeg{key: m[1]})
		} else {
			i, _ := strconv.Atoi(m[2])
			out = append(out, pathSeg{index: i, isIndex: true})
		}
	}
	return out
}

// lookup 按路径段从实际值里取值；只支持一层 map 定位起点（键展开后逐段深入）。
func lookup(m map[string]any, s seg) (any, bool) {
	var cur any = m
	for i, ps := range s.segs {
		if ps.isIndex {
			arr, ok := cur.([]any)
			if !ok || ps.index >= len(arr) {
				return nil, false
			}
			cur = arr[ps.index]
			continue
		}
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		// 最后一段：区分「键不存在」与「键存在值为 null」
		if i == len(s.segs)-1 {
			v, present := mm[ps.key]
			return v, present
		}
		cur, ok = mm[ps.key]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func isNull(v any) bool { return v == nil }

// expandKeys 把带点路径/下标的键展开成独立段。
// 冲突键（"a" 与 "a.b" 同时写）不做合并——按声明顺序各验各的。
func expandKeys(m map[string]any) []seg {
	out := make([]seg, 0, len(m))
	for k, v := range m {
		out = append(out, seg{full: k, segs: parseKeyPath(k), value: v})
	}
	return out
}

// checkArray：期望数组——字面空数组 = 实际必须是空数组；
// 否则包含 + 一一对应：每个期望元素在实际数组里找一个未被消费的元素对上。
func checkArray(path string, actual any, expect []any, diffs *[]string) {
	if len(expect) == 0 {
		ar, ok := actual.([]any)
		if !ok || len(ar) != 0 {
			*diffs = append(*diffs, fmt.Sprintf("%s：期望空数组 []，实际 %s", path, render(actual)))
		}
		return
	}
	ar, ok := actual.([]any)
	if !ok {
		*diffs = append(*diffs, fmt.Sprintf("%s：期望数组，实际 %s", path, render(actual)))
		return
	}
	consumed := make([]bool, len(ar))
	var match func(i int) bool
	match = func(i int) bool {
		if i == len(expect) {
			return true
		}
		for j := range ar {
			if consumed[j] {
				continue
			}
			var d []string
			checkValue(fmt.Sprintf("%s[%d]", path, j), ar[j], expect[i], &d)
			if len(d) == 0 {
				consumed[j] = true
				if match(i + 1) {
					return true
				}
				consumed[j] = false // 回溯：这个元素留给后面的期望元素
			}
		}
		return false
	}
	if !match(0) {
		*diffs = append(*diffs, fmt.Sprintf("%s：数组包含失败——%d 个期望元素无法与实际数组一一对应（同一实际元素只能消费一次），实际 %s", path, len(expect), render(actual)))
	}
}

func checkScalar(path string, actual, expect any, diffs *[]string) {
	if !scalarEqual(actual, expect) {
		*diffs = append(*diffs, fmt.Sprintf("%s：期望 %s，实际 %s", path, render(expect), render(actual)))
	}
}

// scalarEqual 类型敏感：数字比数字（int/float64 统一为数值），字符串比字符串，布尔比布尔，null 比 null。
func scalarEqual(actual, expect any) bool {
	if expect == nil {
		return actual == nil
	}
	switch e := expect.(type) {
	case string:
		a, ok := actual.(string)
		return ok && a == e
	case bool:
		a, ok := actual.(bool)
		return ok && a == e
	case int, int64, float64:
		af, ok := toFloat(actual)
		if !ok {
			return false // 字符串数字不等（类型敏感）
		}
		ef, _ := toFloat(e)
		return af == ef
	}
	return false
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case float64:
		return t, true
	}
	return 0, false
}

func render(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(t)
	case map[string]any:
		return fmt.Sprintf("对象(%d键)", len(t))
	case []any:
		return fmt.Sprintf("数组(%d项)", len(t))
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	}
	return fmt.Sprint(v)
}

// ---------- 占位符 ----------

// placeholderNames 占位符名全集（reg 是 regex 的别名）。
var placeholderNames = map[string]bool{
	"any": true, "regex": true, "int": true, "num": true, "in": true,
	"nonempty": true, "uuid": true, "date": true, "datetime": true, "iso": true,
}

// ValidateExpectValue 加载期校验期望值里的校验占位符。写了 `<<...>>` 就必须合法——
// 名字不在 10 个之内现在会静默落到字面量比较（跑到断言才给一个误导性的"不相等"），
// 所以提前拦：未知名、regex 表达式非法、int/num/in 缺格式都在加载期报。
// 返回问题列表（空 = 通过）。
func ValidateExpectValue(v any) []string {
	var problems []string
	validate(v, "", &problems)
	return problems
}

func validate(v any, path string, problems *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, sub := range t {
			p := k
			if path != "" {
				p = path + "." + k
			}
			validate(sub, p, problems)
		}
	case []any:
		for i, sub := range t {
			validate(sub, fmt.Sprintf("%s[%d]", path, i), problems)
		}
	case string:
		if !strings.HasPrefix(t, "<<") || !strings.HasSuffix(t, ">>") || len(t) < 4 {
			return
		}
		inner := t[2 : len(t)-2]
		name, arg := inner, ""
		if i := strings.Index(inner, "|"); i >= 0 {
			name, arg = inner[:i], inner[i+1:]
		}
		if name == "reg" {
			name = "regex"
		}
		if !placeholderNames[name] {
			*problems = append(*problems, fmt.Sprintf("%s：未知校验占位符名 %q（可用：any/regex(reg)/int/num/in/nonempty/uuid/date/datetime/iso）", path, name))
			return
		}
		switch name {
		case "regex":
			if arg == "" {
				*problems = append(*problems, fmt.Sprintf("%s：<<regex>> 缺格式", path))
			} else if _, err := regexp.Compile(arg); err != nil {
				*problems = append(*problems, fmt.Sprintf("%s：<<regex>> 表达式非法：%v", path, err))
			}
		case "int", "in":
			if arg == "" {
				*problems = append(*problems, fmt.Sprintf("%s：<<%s>> 缺格式（写法 <<名称|格式>>）", path, name))
			}
		case "num":
			// <<num>> 可不写参数：只验是 JSON 数字类型；<<num|min,max>> 才带区间。
		}
	}
}

type placeholder struct {
	name string
	arg  string
}

// parsePlaceholder：值以 << 开头、>> 结尾才解析；只在第一个 | 切开名字与格式；
// 只有 int/num/in 把格式按 , 拆参数（此处先存原文，判定时拆）；regex 的格式整体不拆。别名 reg = regex。
func parsePlaceholder(v any) (*placeholder, bool) {
	s, ok := v.(string)
	if !ok || len(s) < 4 || !strings.HasPrefix(s, "<<") || !strings.HasSuffix(s, ">>") {
		return nil, false
	}
	inner := s[2 : len(s)-2]
	name, arg := inner, ""
	if i := strings.Index(inner, "|"); i >= 0 {
		name, arg = inner[:i], inner[i+1:]
	}
	if name == "reg" {
		name = "regex" // 别名，同一实现
	}
	switch name {
	case "any", "regex", "int", "num", "in", "nonempty", "uuid", "date", "datetime", "iso":
		return &placeholder{name: name, arg: arg}, true
	}
	return nil, false
}

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	dateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	datetimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$`)
	isoRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
)

// checkPlaceholder 返回差异描述（空 = 通过）。
func checkPlaceholder(path string, actual any, ph *placeholder) string {
	switch ph.name {
	case "any":
		return "" // 只验存在，任何值都算对（含 null、空串）
	case "nonempty":
		if isEmpty(actual) {
			return fmt.Sprintf("%s：期望非空（<<nonempty>>），实际 %s", path, render(actual))
		}
		return ""
	case "uuid":
		if s, ok := actual.(string); ok && uuidRe.MatchString(s) {
			return ""
		}
		return fmt.Sprintf("%s：期望 UUID v4 格式，实际 %s", path, render(actual))
	case "date":
		if s, ok := actual.(string); ok && dateRe.MatchString(s) {
			return ""
		}
		return fmt.Sprintf("%s：期望 YYYY-MM-DD 格式，实际 %s", path, render(actual))
	case "datetime":
		if s, ok := actual.(string); ok && datetimeRe.MatchString(s) {
			return ""
		}
		return fmt.Sprintf("%s：期望 YYYY-MM-DD HH:mm:ss 格式，实际 %s", path, render(actual))
	case "iso":
		if s, ok := actual.(string); ok && isoRe.MatchString(s) {
			return ""
		}
		return fmt.Sprintf("%s：期望 ISO8601 格式，实际 %s", path, render(actual))
	case "regex":
		if ph.arg == "" {
			return fmt.Sprintf("%s：<<regex>> 缺格式", path)
		}
		re, err := regexp.Compile(ph.arg)
		if err != nil {
			return fmt.Sprintf("%s：<<regex>> 表达式非法：%v", path, err)
		}
		if re.MatchString(toString(actual)) {
			return ""
		}
		return fmt.Sprintf("%s：期望匹配 /%s/，实际 %s", path, ph.arg, render(actual))
	case "int", "num":
		af, ok := toFloat(actual)
		if !ok {
			return fmt.Sprintf("%s：期望数字类型（<<%s>>），实际 %s（字符串数字不算）", path, ph.name, render(actual))
		}
		if ph.name == "int" && af != float64(int64(af)) {
			return fmt.Sprintf("%s：期望整数（<<int>>），实际 %s", path, render(actual))
		}
		lo, hi, hasRange, err := parseRange(ph.arg)
		if err != nil {
			return fmt.Sprintf("%s：<<%s>> 格式非法：%v", path, ph.name, err)
		}
		if hasRange {
			if lo != "" && af < mustFloat(lo) {
				return fmt.Sprintf("%s：期望 >= %s，实际 %s", path, lo, render(actual))
			}
			if hi != "" && af > mustFloat(hi) {
				return fmt.Sprintf("%s：期望 <= %s，实际 %s", path, hi, render(actual))
			}
		}
		return ""
	case "in":
		if ph.arg == "" {
			return fmt.Sprintf("%s：<<in>> 缺枚举列表", path)
		}
		s := toString(actual)
		for _, item := range strings.Split(ph.arg, ",") {
			if strings.TrimSpace(item) == s {
				return ""
			}
		}
		return fmt.Sprintf("%s：期望枚举之一 [%s]，实际 %s", path, ph.arg, render(actual))
	}
	return ""
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false // 0、false 是合法值，算非空
}

// parseRange：格式 min,max；边界可省（<<int|,100>> / <<int|0,>>）。
// 只有 int/num/in 拆逗号；in 在上面自己拆。
func parseRange(arg string) (lo, hi string, hasRange bool, err error) {
	if arg == "" {
		return "", "", false, nil
	}
	parts := strings.Split(arg, ",")
	if len(parts) != 2 {
		return "", "", false, fmt.Errorf("应为 min,max，实际 %q", arg)
	}
	lo, hi = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if lo != "" {
		if _, e := strconv.ParseFloat(lo, 64); e != nil {
			return "", "", false, fmt.Errorf("min 非数字：%q", lo)
		}
	}
	if hi != "" {
		if _, e := strconv.ParseFloat(hi, 64); e != nil {
			return "", "", false, fmt.Errorf("max 非数字：%q", hi)
		}
	}
	return lo, hi, true, nil
}

func mustFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func toString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}
