// 变量静态校验（加载期错误语义）：
//
//	变量未定义 / 跨用例引用的用例不存在或还没执行 / 格式串非法 → 退出码 2，拒绝开始。
//	被跨用例引用的用例必须排在引用者之前。
package testcase

import (
	"fmt"

	"github.com/ran-code/cross-assert/internal/variable"
)

// collectVarNames 收集一个用例里"已定义"的变量名：顶层 var 键 + 各步骤提取名（含 then 递归）。
func collectVarNames(c *Case) map[string]bool {
	names := map[string]bool{}
	for k := range c.Var {
		names[k] = true
	}
	collectExtractNames(c.Steps, names)
	return names
}

func collectExtractNames(steps []Step, names map[string]bool) {
	for i := range steps {
		for k := range steps[i].Var {
			names[k] = true
		}
		if steps[i].Async != nil {
			collectExtractNames(steps[i].Async.Then, names)
		}
	}
}

// ValidateVarRefs 静态检查一个用例里所有 {{...}} 引用。
// order：用例 ID → 执行位置（0 起）——跨用例引用的用例必须排在引用者之前。
func ValidateVarRefs(c *Case, order map[string]int, allCaseIDs map[string]bool) error {
	known := collectVarNames(c)

	var walkString func(s string) error
	walkString = func(s string) error {
		return variable.ValidateString(s, known, allCaseIDs)
	}
	var walkValue func(v any) error
	walkValue = func(v any) error {
		switch t := v.(type) {
		case string:
			return walkString(t)
		case map[string]any:
			for _, val := range t {
				if err := walkValue(val); err != nil {
					return err
				}
			}
		case []any:
			for _, val := range t {
				if err := walkValue(val); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var walkAssert func(ab *AssertBlock, where string) error
	walkAssert = func(ab *AssertBlock, where string) error {
		if ab == nil {
			return nil
		}
		if ab.Response != nil {
			if err := walkValue(ab.Response.Body); err != nil {
				return fmt.Errorf("%s.response.body：%v", where, err)
			}
			for k, v := range ab.Response.Header {
				if err := walkString(v); err != nil {
					return fmt.Errorf("%s.response.header.%s：%v", where, k, err)
				}
			}
		}
		if ab.Log != nil {
			all := append(append(append(append([]string{}, ab.Log.Require...), ab.Log.Forbid...), ab.Log.Sequence...), ab.Log.Info...)
			for _, s := range all {
				if err := walkString(s); err != nil {
					return fmt.Errorf("%s.log：%v", where, err)
				}
			}
		}
		for i, sc := range ab.StoreCheck {
			if err := walkString(sc.Query); err != nil {
				return fmt.Errorf("%s.store[%d].query：%v", where, i, err)
			}
			if err := walkValue(sc.Expect); err != nil {
				return fmt.Errorf("%s.store[%d].assert：%v", where, i, err)
			}
		}
		return nil
	}
	var walkSteps func(steps []Step) error
	walkSteps = func(steps []Step) error {
		for i := range steps {
			st := &steps[i]
			where := fmt.Sprintf("%s 步骤 %d", c.ID, i+1)
			if err := walkString(st.Name); err != nil {
				return err
			}
			if st.Request != nil {
				if err := walkString(st.Request.Method); err != nil {
					return fmt.Errorf("%s request.method：%v", where, err)
				}
				if err := walkString(st.Request.Path); err != nil {
					return fmt.Errorf("%s request.path：%v", where, err)
				}
				for k, v := range st.Request.Header {
					if err := walkString(v); err != nil {
						return fmt.Errorf("%s request.header.%s：%v", where, k, err)
					}
				}
				if err := walkValue(st.Request.Body); err != nil {
					return fmt.Errorf("%s request.body：%v", where, err)
				}
			}
			if st.Exec != nil {
				if err := walkString(st.Exec.Run); err != nil {
					return fmt.Errorf("%s exec.run：%v", where, err)
				}
			}
			if err := walkAssert(st.Assert, where); err != nil {
				return err
			}
			if st.Async != nil {
				for j := range st.Async.Expect {
					exp := &st.Async.Expect[j]
					ewhere := fmt.Sprintf("%s assert[%d]", where, j)
					if err := walkString(exp.Match.URL); err != nil {
						return fmt.Errorf("%s match.url：%v", ewhere, err)
					}
					for k, v := range exp.Match.Header {
						if err := walkString(v); err != nil {
							return fmt.Errorf("%s match.header.%s：%v", ewhere, k, err)
						}
					}
					if err := walkValue(exp.Match.Body); err != nil {
						return fmt.Errorf("%s match.body：%v", ewhere, err)
					}
					if err := walkValue(exp.MockResponse.Body); err != nil {
						return fmt.Errorf("%s mock_response.body：%v", ewhere, err)
					}
					if err := walkAssert(exp.Assert, ewhere+".assert"); err != nil {
						return err
					}
				}
				if err := walkSteps(st.Async.Then); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walkSteps(c.Steps); err != nil {
		return err
	}
	return checkCrossRefOrder(c, order)
}

// CaseRefsOf 导出：一个用例直接引用了哪些前置用例的 id（{{caseID.*}}）。
// 子集重跑的依赖闭包用它计算。
func CaseRefsOf(c *Case) []string {
	var refs []string
	collectCaseRefs(c, &refs)
	return refs
}

// checkCrossRefOrder：{{caseID.var}} 引用的用例必须排在引用者之前。
func checkCrossRefOrder(c *Case, order map[string]int) error {
	var refs []string
	collectCaseRefs(c, &refs)
	for _, ref := range refs {
		if order[ref] >= order[c.ID] {
			return fmt.Errorf("用例 %s 引用了 {{%s.*}}，但 %s 排在它之后（被引用的用例必须排在前面）", c.ID, ref, ref)
		}
	}
	return nil
}

func collectCaseRefs(c *Case, refs *[]string) {
	var scanString func(s string)
	scanString = func(s string) {
		*refs = append(*refs, variable.CaseRefs(s)...)
	}
	var scanValue func(v any)
	scanValue = func(v any) {
		switch t := v.(type) {
		case string:
			scanString(t)
		case map[string]any:
			for _, val := range t {
				scanValue(val)
			}
		case []any:
			for _, val := range t {
				scanValue(val)
			}
		}
	}
	var walkAssert func(ab *AssertBlock)
	walkAssert = func(ab *AssertBlock) {
		if ab == nil {
			return
		}
		if ab.Response != nil {
			scanValue(ab.Response.Body)
			for _, v := range ab.Response.Header {
				scanString(v)
			}
		}
		if ab.Log != nil {
			for _, s := range append(append(append(append([]string{}, ab.Log.Require...), ab.Log.Forbid...), ab.Log.Sequence...), ab.Log.Info...) {
				scanString(s)
			}
		}
		for _, sc := range ab.StoreCheck {
			scanString(sc.Query)
			scanValue(sc.Expect)
		}
	}
	var walk func(steps []Step)
	walk = func(steps []Step) {
		for i := range steps {
			st := &steps[i]
			if st.Request != nil {
				scanString(st.Request.Path)
				for _, v := range st.Request.Header {
					scanString(v)
				}
				scanValue(st.Request.Body)
			}
			if st.Exec != nil {
				scanString(st.Exec.Run)
			}
			for k := range st.Var {
				scanString(c.Var[k])
			}
			walkAssert(st.Assert)
			if st.Async != nil {
				for j := range st.Async.Expect {
					exp := &st.Async.Expect[j]
					scanString(exp.Match.URL)
					for _, v := range exp.Match.Header {
						scanString(v)
					}
					scanValue(exp.Match.Body)
					scanValue(exp.MockResponse.Body)
					walkAssert(exp.Assert)
				}
				walk(st.Async.Then)
			}
		}
	}
	// 顶层 var 的表达式（跨用例别名）也要查
	for _, expr := range c.Var {
		scanString(expr)
	}
	walk(c.Steps)
}
