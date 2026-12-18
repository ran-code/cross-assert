package runner

import (
	"strings"
	"testing"

	"github.com/ran-code/cross-assert/internal/listener"
	"github.com/ran-code/cross-assert/internal/testcase"
)

// runner 的执行主路径由 scripts/run-demo.sh all 端到端覆盖（官方 5/5 + README 示例 1/1）。
// 这里针对可独立验证的纯逻辑补单测：错误分类、编排索引、报告摘要与调用记录转换。

func TestFailCategory(t *testing.T) {
	cases := []struct {
		name string
		code int
		want string
	}{
		{"被测服务问题归 service", 1, "service"},
		{"工具环境问题归 tool", 2, "tool"},
		{"通过也不误判为 service", 0, "tool"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := failCategory(tc.code); got != tc.want {
				t.Errorf("failCategory(%d) = %q, want %q", tc.code, got, tc.want)
			}
		})
	}
}

func TestFrontSyncIndex(t *testing.T) {
	sync := func() testcase.Step { return testcase.Step{Kind: "sync"} }
	async := func() testcase.Step { return testcase.Step{Kind: "async"} }
	assert := func() testcase.Step { return testcase.Step{Kind: "assert"} }

	cases := []struct {
		name  string
		steps []testcase.Step
		async int
		want  int
	}{
		{"前置最近一个 sync", []testcase.Step{sync(), assert(), sync(), assert()}, 3, 2},
		{"无前置 sync", []testcase.Step{assert(), sync()}, 0, -1},
		{"async 自己不算前置", []testcase.Step{async(), sync()}, 0, -1},
		{"紧邻 sync", []testcase.Step{sync(), async()}, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := frontSyncIndex(tc.steps, tc.async); got != tc.want {
				t.Errorf("frontSyncIndex = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStepTitle(t *testing.T) {
	named := &testcase.Step{Name: "下单"}
	if got := stepTitle(named, 0, 3); got != "下单" {
		t.Errorf("有名字应直接用：%q", got)
	}
	unnamed := &testcase.Step{}
	if got := stepTitle(unnamed, 1, 3); got != "步骤 2/3" {
		t.Errorf("无名字应按序号：%q", got)
	}
}

func TestStepDetail(t *testing.T) {
	cases := []struct {
		name string
		step testcase.Step
		want string
	}{
		{
			"sync 带请求行",
			testcase.Step{Kind: "sync", Request: &testcase.Request{Method: "POST", Path: "/api/orders"}},
			"POST /api/orders",
		},
		{
			"exec 带 store 与语句",
			testcase.Step{Kind: "sync", Exec: &testcase.Exec{Store: "db", Run: "UPDATE t SET x=1"}},
			"exec db：UPDATE t SET x=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stepDetail(&tc.step); got != tc.want {
				t.Errorf("stepDetail = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLogRuleDesc(t *testing.T) {
	la := &testcase.LogAssert{
		Require:  []string{"created", "shipped"},
		Forbid:   []string{"error"},
		Sequence: []string{"a", "b"},
		WaitMS:   500,
	}
	got := logRuleDesc(la)
	for _, frag := range []string{"require[created, shipped]", "forbid[error]", "sequence[a → b]", "wait_ms=500"} {
		if !strings.Contains(got, frag) {
			t.Errorf("摘要 %q 缺少片段 %q", got, frag)
		}
	}
	if got := logRuleDesc(&testcase.LogAssert{}); got != "" {
		t.Errorf("空规则摘要应为空串，实际 %q", got)
	}
}

func TestIgnoreListAndBatchToDown(t *testing.T) {
	call := &listener.CallRecord{
		ArrivePort: "18080", Method: "POST", URL: "/api/callback",
		Header: map[string]string{"X-T": "v"}, Body: "payload",
		Matched: true, Which: "expect[0]", ParamErr: "param mismatch",
		RespStatus: 200, RespBody: "ok", RespDelayMS: 12,
	}
	batch := &listener.Batch{Calls: []*listener.CallRecord{call}, Mismatch: []*listener.CallRecord{call}}

	down := batchToDown(batch)
	if len(down) != 2 {
		t.Fatalf("命中与不符都应进报告，实际 %d 条", len(down))
	}
	if !down[0].Matched || down[1].Matched {
		t.Errorf("命中标记错误：%v / %v", down[0].Matched, down[1].Matched)
	}
	if down[0].RespStatus != 200 || down[0].RespDelay != 12 {
		t.Errorf("应答现场丢失：%+v", down[0])
	}
	if down[1].ParamErr != "param mismatch" {
		t.Errorf("不符调用的差异说明丢失：%q", down[1].ParamErr)
	}

	ignored := ignoreList([]*listener.CallRecord{call})
	if len(ignored) != 1 || ignored[0].URL != "/api/callback" {
		t.Errorf("忽略调用列表错误：%+v", ignored)
	}
}
