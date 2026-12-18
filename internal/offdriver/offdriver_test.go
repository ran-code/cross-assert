package offdriver

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ran-code/cross-assert/internal/driver"
)

// 官方 driver 连库/连接 redis 的行为由 scripts/run-demo.sh all 端到端覆盖
// （mysql/redis 的 query/exec/reset 与通配符 DEL 都在官方用例里跑过）。
// 这里补的是不依赖外部服务的纯逻辑：协议层配置取值、结果归一、未知类型报错。

func TestHandleUnknownType(t *testing.T) {
	resp := Handle(&driver.Request{Type: "mongodb", Action: "query"})
	if resp.OK {
		t.Fatal("未知类型应返回 ok:false")
	}
	if resp.Error == "" || !strings.Contains(resp.Error, "mysql") || !strings.Contains(resp.Error, "redis") {
		t.Errorf("报错应说明内置类型有哪些，实际：%q", resp.Error)
	}
}

func TestStr(t *testing.T) {
	m := map[string]any{"host": "db.internal", "empty": "", "port": 3306}
	cases := []struct {
		key  string
		def  string
		want string
	}{
		{"host", "localhost", "db.internal"},
		{"missing", "localhost", "localhost"},
		{"empty", "localhost", "localhost"}, // 空串按缺省处理
		{"port", "x", "x"},                  // 非字符串按缺省处理
	}
	for _, tc := range cases {
		if got := str(m, tc.key, tc.def); got != tc.want {
			t.Errorf("str(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestIntVal(t *testing.T) {
	cases := []struct {
		name string
		in   any
		def  int
		want int
	}{
		{"float64（JSON 数字）", float64(3306), 6379, 3306},
		{"int", 8080, 6379, 8080},
		{"字符串数字", "3307", 6379, 3307},
		{"nil 用缺省", nil, 6379, 6379},
		{"空串用缺省", "", 6379, 6379},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := intVal(tc.in, tc.def); got != tc.want {
				t.Errorf("intVal(%v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestWrapRows(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want []map[string]any
	}{
		{
			"标量包成一行", "CREATED",
			[]map[string]any{{"result": "CREATED"}},
		},
		{
			"数组逐项包行", []any{"a", "b"},
			[]map[string]any{{"result": "a"}, {"result": "b"}},
		},
		{
			"null 也包成一行", nil,
			[]map[string]any{{"result": nil}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapRows(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("wrapRows = %#v, want %#v", got, tc.want)
			}
			if got == nil {
				t.Error("wrapRows 必须返回非 nil 数组——一行语义要区分 0 行")
			}
		})
	}
}

func TestAffectedOf(t *testing.T) {
	cases := []struct {
		in   any
		want int64
	}{
		{int64(7), 7},
		{"OK", 1}, // SET 返回 OK，视为影响 1
		{nil, 1},
	}
	for _, tc := range cases {
		if got := affectedOf(tc.in); got != tc.want {
			t.Errorf("affectedOf(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestNormalize(t *testing.T) {
	// []byte → 字符串
	if got := normalize([]byte("hello")); got != "hello" {
		t.Errorf("[]byte 应转字符串，实际 %#v", got)
	}
	// time.Time → ISO 8601
	tm := time.Date(2026, 12, 18, 10, 30, 5, 123000000, time.UTC)
	want := "2026-12-18T10:30:05.123Z"
	if got := normalize(tm); got != want {
		t.Errorf("time.Time = %v, want %q", got, want)
	}
	// 指针解引用；nil 指针保持 null
	n := 42
	if got := normalize(&n); got != 42 {
		t.Errorf("指针应解引用，实际 %#v", got)
	}
	var np *int
	if got := normalize(np); got != nil {
		t.Errorf("nil 指针应保持 null，实际 %#v", got)
	}
	// 普通值原样
	if got := normalize(3.14); got != 3.14 {
		t.Errorf("浮点应原样，实际 %#v", got)
	}
}

func TestReflectNew(t *testing.T) {
	p := reflectNew(reflect.TypeOf(int64(0)))
	if reflect.TypeOf(p) != reflect.TypeOf((*int64)(nil)) {
		t.Errorf("应按 ScanType 造指针，实际 %T", p)
	}
	if got := reflectNew(nil); reflect.TypeOf(got) != reflect.TypeOf((*any)(nil)) {
		t.Errorf("nil 类型应造 *any 供 Scan，实际 %T", got)
	}
}
