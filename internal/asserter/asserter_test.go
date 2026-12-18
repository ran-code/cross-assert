package asserter

import "testing"

// 加载期校验与执行期判定必须对同一写法给出一致结论：
// <<num>> 无参数合法（只验数字类型），<<int>>/<<in>> 无参数非法。
func TestNumPlaceholderWithoutArg(t *testing.T) {
	cases := []struct {
		name      string
		expect    string
		wantValid bool
	}{
		{"num 无参数", "<<num>>", true},
		{"num 带区间", "<<num|0,10>>", true},
		{"int 无参数", "<<int>>", false},
		{"in 无参数", "<<in>>", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := len(ValidateExpectValue(c.expect)) == 0
			if got != c.wantValid {
				t.Fatalf("ValidateExpectValue(%q) 合法=%v，期望 %v", c.expect, got, c.wantValid)
			}
		})
	}
}

func TestNumCheck(t *testing.T) {
	if diffs := Check(float64(24680), "<<num>>"); len(diffs) != 0 {
		t.Fatalf("数字应通过 <<num>>，实际差异：%v", diffs)
	}
	if diffs := Check("24680", "<<num>>"); len(diffs) == 0 {
		t.Fatal("字符串数字不应通过 <<num>>（类型敏感）")
	}
	if diffs := Check(float64(24680), "<<num|1,100000>>"); len(diffs) != 0 {
		t.Fatalf("区间内的数字应通过 <<num|1,100000>>，实际差异：%v", diffs)
	}
}
