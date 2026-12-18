package testcase

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func parseStepsYAML(t *testing.T, src string) ([]Step, error) {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("测试 YAML 本身非法：%v", err)
	}
	return parseSteps(doc["step"], "test-case", "用例")
}

func TestSyncGroupedEquivalentToSingle(t *testing.T) {
	single := `
step:
  - sync:
      name: 下单
      request: { method: POST, path: /api/orders }
  - sync:
      name: 查询
      request: { method: GET, path: /api/orders/x }
`
	grouped := `
step:
  - sync:
      - name: 下单
        request: { method: POST, path: /api/orders }
      - name: 查询
        request: { method: GET, path: /api/orders/x }
`
	a, err := parseStepsYAML(t, single)
	if err != nil {
		t.Fatalf("单条写法解析失败：%v", err)
	}
	b, err := parseStepsYAML(t, grouped)
	if err != nil {
		t.Fatalf("成组写法解析失败：%v", err)
	}
	if len(a) != 2 || len(b) != 2 {
		t.Fatalf("步骤数应为 2，实际单条=%d 成组=%d", len(a), len(b))
	}
	for i := range a {
		if a[i].Kind != b[i].Kind || a[i].Name != b[i].Name || a[i].Request.Path != b[i].Request.Path {
			t.Errorf("第 %d 步两种写法不等价：%+v vs %+v", i+1, a[i], b[i])
		}
	}
}

func TestAllKindsGrouped(t *testing.T) {
	src := `
step:
  - sync:
      - name: 下单
        request: { method: POST, path: /api/orders }
      - name: 支付
        request: { method: POST, path: /api/pay }
  - async:
      - name: 等渠道
        assert:
          - match: { url: /legacy/notify }
            mock_response: { status: 200, body: {} }
  - assert:
      - name: 核对存储
        store:
          - id: s
            query: "{}"
            assert: {}
`
	steps, err := parseStepsYAML(t, src)
	if err != nil {
		t.Fatalf("三种原语成组解析失败：%v", err)
	}
	if len(steps) != 4 {
		t.Fatalf("应展平为 4 步，实际 %d", len(steps))
	}
	for i, want := range []string{"sync", "sync", "async", "assert"} {
		if steps[i].Kind != want {
			t.Errorf("第 %d 步 kind=%s，期望 %s", i+1, steps[i].Kind, want)
		}
	}
}

func TestSyncGroupedWithAsyncAndAssert(t *testing.T) {
	src := `
step:
  - sync:
      - name: 下单
        request: { method: POST, path: /api/orders }
      - name: 支付
        request: { method: POST, path: /api/pay }
  - async:
      name: 等渠道
      assert:
        - match: { url: /legacy/notify }
          mock_response: { status: 200, body: {} }
  - assert:
      name: 核对
      store:
        - id: s
          query: "{}"
          assert: {}
`
	steps, err := parseStepsYAML(t, src)
	if err != nil {
		t.Fatalf("混合解析失败：%v", err)
	}
	if len(steps) != 4 {
		t.Fatalf("应展平为 4 步，实际 %d", len(steps))
	}
	for i, want := range []string{"sync", "sync", "async", "assert"} {
		if steps[i].Kind != want {
			t.Errorf("第 %d 步 kind=%s，期望 %s", i+1, steps[i].Kind, want)
		}
	}
}

func TestSyncGroupedErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"空列表", "step:\n  - sync: []\n", "列表不能为空"},
		{"item 非对象", "step:\n  - sync:\n      - 字符串\n", "第 1 项必须是对象"},
		{"item 缺字段", "step:\n  - sync:\n      - name: 无请求\n", "二选一且必有其一"},
		{"async 空列表", "step:\n  - async: []\n", "async 列表不能为空"},
		{"assert item 非对象", "step:\n  - assert:\n      - 字符串\n", "assert 第 1 项必须是对象"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseStepsYAML(t, tc.src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误含 %q，实际 %v", tc.want, err)
			}
		})
	}
}

func TestLoadOneRegexDoubleQuoteHint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "case.yaml")
	src := "id: c\nstep:\n  - sync:\n      name: x\n      request: { method: GET, path: /x }\n      assert:\n        response:\n          body:\n            orderId: \"<<regex|^ORDER-\\d{8}$>>\"\n"
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadOne(p)
	if err == nil || !strings.Contains(err.Error(), "正则占位符不要加双引号") {
		t.Fatalf("期望正则引号提示，实际 %v", err)
	}
}
