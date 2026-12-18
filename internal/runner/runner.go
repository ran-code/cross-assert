// Package runner：一期任务 14——用例编排执行器。
//
// 第 1 批：配置 → 变量 → 请求 → 响应断言闭环。
// 第 2 批：async（按需挂载 expect / 等待判定 / 等待结束作废 / then 递归）。
// 第 3 批：store（driver）、exec 形态、reset。
// 第 4 批：log 断言（步骤级推进 offset / 内层窗口不推进）。
// 第 5 批：报告采集（JSON + 文本落盘 report/，还原现场，一律不回显 config）。
package runner

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ran-code/cross-assert/internal/asserter"
	"github.com/ran-code/cross-assert/internal/config"
	"github.com/ran-code/cross-assert/internal/driver"
	"github.com/ran-code/cross-assert/internal/executor"
	"github.com/ran-code/cross-assert/internal/listener"
	"github.com/ran-code/cross-assert/internal/logreader"
	"github.com/ran-code/cross-assert/internal/report"
	"github.com/ran-code/cross-assert/internal/testcase"
	"github.com/ran-code/cross-assert/internal/variable"
)

// RunCases 按 case 顺序逐用例、逐步骤执行（fail-fast：任一失败立即中断）。
// rootDir 用于 reset 脚本内容读取（路径相对根目录；报文传内容不传路径）与报告落盘。
// unregistered 是 case 目录下未登记进清单的用例文件（main 已扫描），记录进报告。
// RunCases 按 case 顺序逐用例、逐步骤执行（fail-fast：任一失败立即中断）。
// rootDir 用于 reset 脚本内容读取（路径相对根目录；报文传内容不传路径）与报告落盘。
// roles：子集重跑的角色映射（用例 id → 为哪些指定用例带入）；nil = 全量跑，全部独立。
// storeIDs：本次运行用到的 store（用例引用 ∪ 配 reset），环境块只收这些。
func RunCases(cfg *config.Config, cases []*testcase.Case, rootDir, service string, unregistered []string, roles map[string][]string, storeIDs []string) int {
	rec := report.NewRun(service)
	rec.UnregisteredCase = unregistered
	rec.SetEnv(cfg, storeIDs) // 执行前记录——中途失败的环境信息同样进报告
	pool := listener.NewPool()
	srv := listener.NewServer(pool, cfg.ListenAddr)
	start := time.Now()

	code := func() int {
		if err := srv.Start(); err != nil {
			fmt.Printf("✗ %v\n", err)
			return int(executor.ToolErr)
		}
		defer srv.Stop()
		return runAll(cfg, cases, rootDir, service, pool, rec, roles)
	}()

	rec.IgnoredSummary(ignoreList(pool.IgnoredRecords()))
	rec.Finish(code, len(cases))
	// 结尾结论行（stdout 直接看结论，不用翻报告）
	cost := time.Since(start)
	if code == int(executor.OK) {
		fmt.Printf("结论：%d/%d 全部通过（总耗时 %.1fs）\n", len(cases), len(cases), cost.Seconds())
	} else if rec.Failure != nil {
		f := rec.Failure
		if f.StepName != "" {
			fmt.Printf("结论：中断于用例 %s 第 %d 步「%s」（退出码 %d，总耗时 %.1fs）\n", f.CaseID, f.StepIndex+1, f.StepName, code, cost.Seconds())
		} else {
			fmt.Printf("结论：中断于用例 %s 准备阶段（退出码 %d，总耗时 %.1fs）\n", f.CaseID, code, cost.Seconds())
		}
	} else {
		fmt.Printf("结论：失败（退出码 %d，总耗时 %.1fs）\n", code, cost.Seconds())
	}
	jp, tp, err := rec.WriteFiles(rootDir)
	if err != nil {
		fmt.Printf("⚠ 报告落盘失败：%v\n", err)
	} else {
		fmt.Printf("报告: %s\n      %s\n", jp, tp)
	}
	return code
}

// runAll reset + 用例编排（报告采集在此完成；错误码即返回值）。
func runAll(cfg *config.Config, cases []*testcase.Case, rootDir, service string, pool *listener.Pool, rec *report.Run, roles map[string][]string) int {
	// reset：全量前，只对配了 reset 的 store 各调一次；没配的不调、不清理。
	// reset 不做变量替换（此时用例变量不存在）。执行记录进报告。
	resetDone := map[string]bool{}
	for i := range cfg.Store {
		s := &cfg.Store[i]
		if s.Reset == nil || resetDone[s.ID] {
			continue
		}
		resetDone[s.ID] = true
		start := time.Now()
		scripts := make([]string, 0, len(s.Reset.Files))
		for _, f := range s.Reset.Files {
			p := f
			if !filepath.IsAbs(p) {
				p = filepath.Join(rootDir, p)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				fmt.Printf("✗ reset store=%s 读取脚本失败：%v\n", s.ID, err)
				rec.AddReset(s.ID, s.Reset.Files, s.Reset.Run, time.Since(start).Milliseconds(), nil, false)
				return int(executor.ToolErr)
			}
			scripts = append(scripts, string(b))
		}
		resp, err := driver.Call(s, &driver.Request{
			Action: "reset", Type: s.Type, Config: s.Config,
			Scripts: scripts, Run: s.Reset.Run,
		}, cfg.DriverTimeoutMS, rootDir)
		dur := time.Since(start).Milliseconds()
		if err != nil {
			fmt.Printf("✗ reset store=%s 失败（退出码 2）：%v\n", s.ID, err)
			rec.AddReset(s.ID, s.Reset.Files, s.Reset.Run, dur, nil, false)
			return int(executor.ToolErr)
		}
		rows, _ := resp.RowsAffected()
		rec.AddReset(s.ID, s.Reset.Files, s.Reset.Run, dur, &rows, true)
		fmt.Printf("━━ reset store=%s（type=%s，%dms，受影响 %d 行）━━\n", s.ID, s.Type, dur, rows)
	}
	if len(resetDone) > 0 {
		fmt.Println()
	}

	finished := map[string]*variable.Store{}
	pending := map[string][]pendingBatch{}
	ctx := &runCtx{cfg: cfg, pool: pool, pending: pending, finished: finished, rootDir: rootDir, rec: rec}
	if cfg.LogPath != "" {
		p := cfg.LogPath
		if !filepath.IsAbs(p) {
			p = filepath.Join(rootDir, p) // log.path 相对根目录解析（设计：相对路径一律相对根目录）
		}
		ctx.logReader = logreader.New(p)
		// 内层断言钩子：命中那一刻执行 log 窗口读（不推进共享 offset）+ store
		pool.InnerAssert = func(b *listener.Batch, expectIdx int, url string, ab *testcase.AssertBlock) []string {
			return ctx.innerAssert(b, ab)
		}
	}
	for i, c := range cases {
		fmt.Printf("━━ 用例 %s [%d/%d]（%s）━━\n", c.ID, i+1, len(cases), c.Name)
		store := variable.NewStore(c.ID)
		res := &variable.Resolver{Current: store, Finished: finished}
		ctx.curRes = res
		caseRec := rec.AddCase(c.ID, c.Name)
		if roles != nil {
			if depFor, isDep := roles[c.ID]; isDep {
				caseRec.Role = "dependency"
				caseRec.DepFor = depFor
			} else {
				caseRec.Role = "independent"
			}
		}

		// 日志基线：用例开始 = 文件当前末尾（只验本次运行产生的日志，不背历史）
		if ctx.logReader != nil {
			if err := ctx.logReader.CaseBaseline(); err != nil {
				fmt.Printf("✗ %v（退出码 2）\n", err)
				caseRec.Status = "blocked"
				ctx.setFailure(caseRec, nil, "log", err.Error(), "tool")
				return failInterrupt(i, int(executor.ToolErr), service, cases)
			}
		}

		// 生成型变量：用例开始生成一次（含跨用例别名）
		for name, expr := range c.Var {
			v, err := res.ReplaceString(expr)
			if err != nil {
				fmt.Printf("  ✗ 生成变量 %s 失败：%v\n", name, err)
				caseRec.Status = "blocked"
				ctx.setFailure(caseRec, nil, "var", err.Error(), "tool")
				return failInterrupt(i, int(executor.ToolErr), service, cases)
			}
			store.Set(name, v)
		}

		code := ctx.runStepList(res, c, c.Steps, store, caseRec, nil)
		if code != int(executor.OK) {
			return failInterrupt(i, code, service, cases)
		}
		caseRec.Status = "pass"
		finished[c.ID] = store
		fmt.Println()
	}
	return int(executor.OK)
}

// failInterrupt fail-fast 中断的收尾输出：列出本次没跑到的用例 + 给出续跑命令
// （续跑 = 子集重跑失败用例，前置依赖闭包自动带入——不做断点续跑：步骤有副作用、
// 变量在内存，从中间续破坏确定性；reset 后整条重跑才是确定语义）。
func failInterrupt(idx int, code int, service string, cases []*testcase.Case) int {
	if rest := cases[idx+1:]; len(rest) > 0 {
		ids := make([]string, len(rest))
		for i, c := range rest {
			ids[i] = c.ID
		}
		fmt.Printf("\n未执行 %d 条：%s\n", len(rest), strings.Join(ids, "、"))
	}
	fmt.Printf("续跑：cross-assert run %s %s（子集重跑失败用例，前置依赖自动带入）\n\n", service, cases[idx].ID)
	return code
}

type runCtx struct {
	cfg       *config.Config
	pool      *listener.Pool
	pending   map[string][]pendingBatch
	finished  map[string]*variable.Store
	rootDir   string
	logReader *logreader.Reader
	curRes    *variable.Resolver // 当前用例的变量解析器（内层断言钩子在命中时刻用）
	rec       *report.Run
}

type pendingBatch struct {
	stepIdx int
	batch   *listener.Batch
}

// runStepList 执行一个步骤列表（顶层或 async.then；then 可再嵌套）。返回 0 = 通过。
// caseRec/outerStep：then 嵌套时 outerStep 非空——内嵌步骤的失败归属到 async 步骤。
func (rc *runCtx) runStepList(res *variable.Resolver, c *testcase.Case, steps []testcase.Step, store *variable.Store, caseRec *report.Case, outerStep *report.Step) int {
	total := len(steps)
	for i := range steps {
		st := &steps[i]
		title := stepTitle(st, i, total)
		var stepRec *report.Step
		if outerStep != nil {
			stepRec = outerStep // then 内嵌步骤：报告归属外层 async 步骤
		} else {
			stepRec = caseRec.AddStep(i, st.Kind, title)
			stepRec.Detail = stepDetail(st)
		}

		switch st.Kind {
		case "sync":
			// 按需挂载：执行前置 sync 之前，把前置 sync 是它的 async 的 expect 挂上。
			// 挂载时完成期望项的变量替换（match.header/body、mock_response.body、url）。
			for j := range steps {
				if steps[j].Kind == "async" && frontSyncIndex(steps, j) == i {
					expects, err := resolveExpects(res, steps[j].Async.Expect)
					if err != nil {
						fmt.Printf("  ✗ %s：%v\n", title, err)
						return rc.failStep(caseRec, stepRec, nil, int(executor.ToolErr), "assert", err.Error())
					}
					batch := rc.pool.Mount(c.ID, j, expects)
					if rc.logReader != nil {
						batch.LogPos = rc.logReader.SnapshotPos() // 步骤开始 offset——内层日志窗口基点
					}
					rc.pending[c.ID] = append(rc.pending[c.ID], pendingBatch{stepIdx: j, batch: batch})
				}
			}
			if st.Exec != nil {
				code, entries := rc.runExecStep(res, st, title)
				stepRec.Assert = append(stepRec.Assert, entries...)
				if code != int(executor.OK) {
					return rc.failStep(caseRec, stepRec, nil, code, "exec", execFailMsg(entries))
				}
				markPass(stepRec)
				continue
			}
			out := rc.runSyncStep(res, st, store)
			stepRec.HTTP = &report.HTTPRecord{
				Method: out.ReqMethod, Path: out.ReqPath, ReqBody: out.ReqBody,
				Status: out.RespStatus, RespBody: out.RespBody, DurationMS: out.DurationMS,
			}
			stepRec.Extracted = out.Extracted
			stepRec.DurationMS = out.DurationMS
			printSync(out, title)
			respEntry := &report.AssertEntry{Source: "response", Expected: out.AssertDesc, Actual: out.ActualDesc}
			if out.OK {
				respEntry.Status = "pass"
			} else {
				respEntry.Status = "fail"
				respEntry.Diff = out.Diffs
				respEntry.Hint = out.Desc
			}
			stepRec.Assert = append(stepRec.Assert, respEntry)
			if !out.OK {
				return rc.failStep(caseRec, stepRec, nil, int(out.Code), "response", out.Desc)
			}
			// request 形态断言块：response 已在执行器里验完；log/store 在这里验
			// （delay_ms 已在执行器内于断言前等待——log/store 读的是等待后的状态）
			if st.Assert != nil && (len(st.Assert.StoreCheck) > 0 || st.Assert.Log != nil) {
				code, entries := rc.runStoreChecks(res, st.Assert.StoreCheck, title)
				stepRec.Assert = append(stepRec.Assert, entries...)
				if code != int(executor.OK) {
					return rc.failStep(caseRec, stepRec, nil, code, "store", storeFailMsg(entries))
				}
				code, entry := rc.runLogAssert(st.Assert.Log, title)
				if entry != nil {
					stepRec.Assert = append(stepRec.Assert, entry)
				}
				if code != int(executor.OK) {
					return rc.failStep(caseRec, stepRec, nil, code, "log", logFailMsg(entry))
				}
			}
			markPass(stepRec)

		case "async":
			batch, ok := rc.popPending(c.ID, i)
			if !ok {
				fmt.Printf("  ✗ %s：assert 未挂载（前置 sync 逻辑错误，属工具缺陷）\n", title)
				return rc.failStep(caseRec, stepRec, nil, int(executor.ToolErr), "async", "assert 未挂载（工具缺陷）")
			}
			timeout := rc.cfg.AsyncTimeoutMS
			if st.Async.TimeoutMS != nil {
				timeout = *st.Async.TimeoutMS
			}
			code, entry, extra, sticky := rc.awaitAsync(batch, title, timeout)
			stepRec.Assert = append(stepRec.Assert, entry)
			stepRec.ExtraCall = extra
			stepRec.StickyCall = sticky
			stepRec.Downstream = batchToDown(batch)
			if code != int(executor.OK) {
				return rc.failStep(caseRec, stepRec, snapshotFromBatch(rc, batch), code, "downstream", assertFailMsg(entry))
			}
			// 等待结束本批 expect 作废（Discard 在 awaitAsync 里做）；then 后续步骤递归
			if len(st.Async.Then) > 0 {
				code := rc.runStepList(res, c, st.Async.Then, store, caseRec, stepRec)
				if code != int(executor.OK) {
					return code
				}
			}
			markPass(stepRec)

		case "assert":
			if st.Assert == nil {
				fmt.Printf("  ✗ %s：assert 步骤缺断言块\n", title)
				return rc.failStep(caseRec, stepRec, nil, int(executor.ToolErr), "assert", "assert 步骤缺断言块")
			}
			delay := rc.cfg.DelayMS
			if st.DelayMS != nil {
				delay = *st.DelayMS
			}
			if delay > 0 {
				time.Sleep(time.Duration(delay) * time.Millisecond)
				stepRec.DurationMS = int64(delay)
			}
			code, entry := rc.runLogAssert(st.Assert.Log, title)
			if entry != nil {
				stepRec.Assert = append(stepRec.Assert, entry)
			}
			if code != int(executor.OK) {
				return rc.failStep(caseRec, stepRec, nil, code, "log", logFailMsg(entry))
			}
			code, entries := rc.runStoreChecks(res, st.Assert.StoreCheck, title)
			stepRec.Assert = append(stepRec.Assert, entries...)
			if code != int(executor.OK) {
				return rc.failStep(caseRec, stepRec, nil, code, "store", storeFailMsg(entries))
			}
			markPass(stepRec)
		}
	}
	return int(executor.OK)
}

// failStep 失败收尾：步骤与用例标 blocked、记 failure、返回退出码。
func (rc *runCtx) failStep(caseRec *report.Case, stepRec *report.Step, snap *report.Snapshot, code int, source, msg string) int {
	caseRec.Status = "blocked"
	stepRec.Status = "blocked"
	if snap != nil {
		stepRec.Snapshot = snap
	}
	rc.setFailure(caseRec, stepRec, source, msg, failCategory(code))
	return code
}

func (rc *runCtx) setFailure(caseRec *report.Case, stepRec *report.Step, source, msg, category string) {
	f := &report.Failure{CaseID: caseRec.ID, Source: source, Message: msg, Category: category}
	if stepRec != nil {
		f.StepIndex = stepRec.Index
		f.StepName = stepRec.Name
	}
	rc.rec.Failure = f
}

func failCategory(code int) string {
	if code == int(executor.CaseFail) {
		return "service"
	}
	return "tool"
}

func markPass(s *report.Step) { s.Status = "pass" }

func assertFailMsg(e *report.AssertEntry) string {
	if e == nil {
		return ""
	}
	if e.Hint != "" {
		return e.Hint
	}
	return strings.Join(e.Diff, "; ")
}

func storeFailMsg(entries []*report.AssertEntry) string {
	for _, e := range entries {
		if e.Status != "pass" {
			return strings.Join(e.Diff, "; ")
		}
	}
	return ""
}

func logFailMsg(e *report.AssertEntry) string {
	if e == nil {
		return ""
	}
	return strings.Join(e.Diff, "; ")
}

func execFailMsg(entries []*report.AssertEntry) string {
	for _, e := range entries {
		if e.Status != "pass" {
			return e.Hint
		}
	}
	return ""
}

func ignoreList(recs []*listener.CallRecord) []struct{ ArrivePort, Method, URL string } {
	out := make([]struct{ ArrivePort, Method, URL string }, len(recs))
	for i, r := range recs {
		out[i] = struct{ ArrivePort, Method, URL string }{r.ArrivePort, r.Method, r.URL}
	}
	return out
}

// snapshotFromBatch 异步失败快照：下游调用原样（到达端口 + method/url/header/body）
// 含参数不符的调用 + 日志窗口。
func snapshotFromBatch(rc *runCtx, batch *listener.Batch) *report.Snapshot {
	sn := &report.Snapshot{}
	for _, call := range batch.Calls {
		sn.DownstreamCall = append(sn.DownstreamCall, &report.DownCall{
			ArrivePort: call.ArrivePort, Method: call.Method, URL: call.URL,
			Header: call.Header, Body: call.Body,
		})
	}
	for _, call := range batch.Mismatch {
		sn.DownstreamCall = append(sn.DownstreamCall, &report.DownCall{
			ArrivePort: call.ArrivePort, Method: call.Method, URL: call.URL,
			Header: call.Header, Body: call.Body,
		})
	}
	if rc.logReader != nil {
		lines, err := rc.logReader.ReadWindow(batch.LogPos)
		if err == nil {
			sn.Log = lines
		}
	}
	return sn
}

// frontSyncIndex：async 的前置 sync = 同层它之前最近的一个 sync（无则 -1，加载期已拦）。
func frontSyncIndex(steps []testcase.Step, asyncIdx int) int {
	for i := asyncIdx - 1; i >= 0; i-- {
		if steps[i].Kind == "sync" {
			return i
		}
	}
	return -1
}

func (rc *runCtx) popPending(caseID string, stepIdx int) (*listener.Batch, bool) {
	l := rc.pending[caseID]
	for i, pb := range l {
		if pb.stepIdx == stepIdx {
			rc.pending[caseID] = append(l[:i], l[i+1:]...)
			return pb.batch, true
		}
	}
	return nil, false
}

// awaitAsync 同步等待：命中满（Done close）或超时。等待结束判定 + 本批 expect 作废（sticky 同废）。
// 返回（退出码，downstream 断言条目，extra_call 计数，sticky_call 计数）。
func (rc *runCtx) awaitAsync(batch *listener.Batch, title string, timeoutMS int) (int, *report.AssertEntry, map[string]int, map[string]int) {
	select {
	case <-batch.Done:
	case <-time.After(time.Duration(timeoutMS) * time.Millisecond):
	}
	rc.pool.Discard(batch)

	// 报告计数：额外调用（allow_extra 命中满后又来的）与 sticky 复用
	extra := map[string]int{}
	sticky := map[string]int{}
	for i := 0; i < batch.ExpectCount(); i++ {
		if batch.IsSticky(i) && batch.HitCount(i) > 1 {
			sticky[fmt.Sprint(i)] = batch.HitCount(i) - 1
		}
		if !batch.IsSticky(i) && batch.HitCount(i) > 1 {
			extra[fmt.Sprint(i)] = batch.HitCount(i) - 1
		}
	}

	entry := &report.AssertEntry{Source: "downstream"}
	if batch.Fatal != "" {
		fmt.Printf("  ✗ %s（退出码 1）：\n      %s\n", title, batch.Fatal)
		entry.Status = "fail"
		entry.Hint = batch.Fatal
		entry.Diff = []string{batch.Fatal}
		return int(executor.CaseFail), entry, extra, sticky
	}
	if len(batch.InnerFail) > 0 {
		fmt.Printf("  ✗ %s（退出码 1）：内层断言不符\n", title)
		for _, d := range batch.InnerFail {
			fmt.Printf("      %s\n", d)
		}
		entry.Status = "fail"
		entry.Hint = "内层断言不符"
		entry.Diff = batch.InnerFail
		return int(executor.CaseFail), entry, extra, sticky
	}
	if !batch.Completed() {
		missing := batch.Missing()
		msg := fmt.Sprintf("等待 %dms 超时，期望未命中满", timeoutMS)
		fmt.Printf("  ✗ %s（退出码 1）：%s\n", title, msg)
		for _, m := range missing {
			fmt.Printf("      - %s\n", m)
		}
		if batch.CallCount() == 0 {
			if rc.pool.IgnoredCount() > 0 {
				fmt.Printf("      - 有调用到达但均未命中期望项（陌生调用只记录不判定，详见报告 ignored_call）\n")
			} else {
				fmt.Printf("      - 全程未收到任何调用，请确认插件已人工启动\n")
			}
		}
		entry.Status = "fail"
		entry.Hint = msg
		entry.Diff = missing
		return int(executor.CaseFail), entry, extra, sticky
	}
	fmt.Printf("  ✓ %s（命中满，%d 次调用）\n", title, batch.CallCount())
	entry.Status = "pass"
	return int(executor.OK), entry, extra, sticky
}

// resolveExpects 挂载前对期望项做变量替换（{{var}} / 生成表达式）。
func resolveExpects(res *variable.Resolver, expects []testcase.Expect) ([]testcase.Expect, error) {
	out := make([]testcase.Expect, len(expects))
	for i := range expects {
		e := expects[i]
		url, err := replaceStr(res, e.Match.URL)
		if err != nil {
			return nil, fmt.Errorf("assert[%d] match.url：%v", i, err)
		}
		e.Match.URL = url
		hdr := map[string]string{}
		for k, v := range e.Match.Header {
			nv, err := replaceStr(res, v)
			if err != nil {
				return nil, fmt.Errorf("assert[%d] match.header.%s：%v", i, k, err)
			}
			hdr[k] = fmt.Sprint(nv)
		}
		e.Match.Header = hdr
		body, err := res.ReplaceValue(e.Match.Body)
		if err != nil {
			return nil, fmt.Errorf("assert[%d] match.body：%v", i, err)
		}
		e.Match.Body = body
		mb, err := res.ReplaceValue(e.MockResponse.Body)
		if err != nil {
			return nil, fmt.Errorf("assert[%d] mock_response.body：%v", i, err)
		}
		e.MockResponse.Body = mb
		out[i] = e
	}
	return out, nil
}

func replaceStr(res *variable.Resolver, s string) (string, error) {
	v, err := res.ReplaceString(s)
	if err != nil {
		return "", err
	}
	if str, ok := v.(string); ok {
		return str, nil
	}
	return fmt.Sprint(v), nil
}

func (rc *runCtx) runSyncStep(res *variable.Resolver, st *testcase.Step, store *variable.Store) *executor.SyncOutcome {
	timeout := rc.cfg.TargetTimeoutMS
	if st.TimeoutMS != nil {
		timeout = *st.TimeoutMS
	}
	sec := &executor.SyncExecutor{
		BaseURL:  rc.cfg.TargetBaseURL,
		Client:   &http.Client{Timeout: time.Duration(timeout) * time.Millisecond},
		Resolver: res,
	}
	delay := rc.cfg.DelayMS
	if st.DelayMS != nil {
		delay = *st.DelayMS
	}
	return sec.RunSync(st, delay, store)
}

// runExecStep exec 形态：driver 写操作触发。写完成（driver 成功返回）即本步骤完成；
// 无响应——var/response 断言加载期已拦。报错 → 退出码 2 中断全量（工具/环境/用例数据问题）；
// 受影响 0 行不算失败（行数进报告，验写入结果用 store 写出来）。
// 返回（退出码，断言条目列表——exec 条目 + store/log 条目）。
func (rc *runCtx) runExecStep(res *variable.Resolver, st *testcase.Step, title string) (int, []*report.AssertEntry) {
	var entries []*report.AssertEntry
	s := rc.cfg.FindStore(st.Exec.Store)
	if s == nil {
		fmt.Printf("  ✗ %s：id %s 未注册（加载期应已拦，属工具缺陷）\n", title, st.Exec.Store)
		return int(executor.ToolErr), entries
	}
	run, err := replaceStr(res, st.Exec.Run)
	if err != nil {
		fmt.Printf("  ✗ %s：exec.run 变量替换失败：%v\n", title, err)
		return int(executor.ToolErr), entries
	}
	start := time.Now()
	resp, err := driver.Call(s, &driver.Request{
		Action: "exec", Type: s.Type, Config: s.Config, Run: run,
	}, rc.cfg.DriverTimeoutMS, rc.rootDir)
	dur := time.Since(start).Milliseconds()
	if err != nil {
		fmt.Printf("  ✗ %s（退出码 2）：exec 失败：%v\n", title, err)
		entries = append(entries, &report.AssertEntry{Source: "exec", Status: "fail", Hint: err.Error()})
		return int(executor.ToolErr), entries
	}
	rows, _ := resp.RowsAffected()
	fmt.Printf("  ✓ %s（exec id=%s，%dms，受影响 %d 行）\n", title, s.ID, dur, rows)
	entries = append(entries, &report.AssertEntry{
		Source: "exec", Status: "pass",
		Hint: fmt.Sprintf("id=%s 受影响 %d 行", s.ID, rows),
	})
	if st.Assert != nil {
		code, se := rc.runStoreChecks(res, st.Assert.StoreCheck, title)
		entries = append(entries, se...)
		if code != int(executor.OK) {
			return code, entries
		}
		code, le := rc.runLogAssert(st.Assert.Log, title)
		if le != nil {
			entries = append(entries, le)
		}
		if code != int(executor.OK) {
			return code, entries
		}
	}
	return int(executor.OK), entries
}

// runLogAssert 日志断言：读增量（wait_ms 内复查 require 直到出现或超时），
// 判定 forbid/require/sequence，info 只展示。步骤级读取推进共享 offset。
// 返回（退出码，断言条目——nil 表示没配 log 断言）。
func (rc *runCtx) runLogAssert(la *testcase.LogAssert, title string) (int, *report.AssertEntry) {
	if la == nil {
		return int(executor.OK), nil
	}
	if rc.logReader == nil {
		fmt.Printf("  ✗ %s：用例含日志断言但未配 log.path（加载期应已拦，属工具缺陷）\n", title)
		return int(executor.ToolErr), &report.AssertEntry{Source: "log", Status: "fail", Hint: "未配 log.path"}
	}
	var collected []string
	start := time.Now()
	for {
		lines, err := rc.logReader.ReadNew()
		if err != nil {
			fmt.Printf("  ✗ %s（退出码 2）：%v\n", title, err)
			return int(executor.ToolErr), &report.AssertEntry{Source: "log", Status: "fail", Hint: err.Error()}
		}
		collected = append(collected, lines...)
		if logreader.RequireSatisfied(collected, la.Require) {
			break
		}
		if la.WaitMS <= 0 || time.Since(start) > time.Duration(la.WaitMS)*time.Millisecond {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	diffs, infoHits := logreader.CheckLog(collected, la.Require, la.Forbid, la.Sequence, la.Info)
	for _, h := range infoHits {
		fmt.Printf("      log.info: %s\n", h)
	}
	entry := &report.AssertEntry{Source: "log", Status: "pass", Diff: diffs, Hint: logRuleDesc(la)}
	if len(diffs) > 0 {
		fmt.Printf("  ✗ %s（退出码 1）：日志断言不符（增量 %d 行）\n", title, len(collected))
		for _, d := range diffs {
			fmt.Printf("      - %s\n", d)
		}
		entry.Status = "fail"
		return int(executor.CaseFail), entry
	}
	if len(collected) > 0 {
		fmt.Printf("      log 增量 %d 行 ✓\n", len(collected))
	}
	return int(executor.OK), entry
}

// logRuleDesc 日志断言规则一行摘要（验了什么）。
func logRuleDesc(la *testcase.LogAssert) string {
	var parts []string
	if len(la.Require) > 0 {
		parts = append(parts, fmt.Sprintf("require[%s]", strings.Join(la.Require, ", ")))
	}
	if len(la.Forbid) > 0 {
		parts = append(parts, fmt.Sprintf("forbid[%s]", strings.Join(la.Forbid, ", ")))
	}
	if len(la.Sequence) > 0 {
		parts = append(parts, fmt.Sprintf("sequence[%s]", strings.Join(la.Sequence, " → ")))
	}
	if la.WaitMS > 0 {
		parts = append(parts, fmt.Sprintf("wait_ms=%d", la.WaitMS))
	}
	return strings.Join(parts, " ")
}

// innerAssert 内层断言钩子（命中那一刻执行）：log 窗口读 [Batch.LogPos, 命中时刻)、
// 不推进共享 offset（sticky 多次命中读同一段不失败）；store 走 driver。
// 内层不做日志等待（命中在同步应答路径上，不能让插件久等）。
func (rc *runCtx) innerAssert(b *listener.Batch, ab *testcase.AssertBlock) []string {
	var diffs []string
	if ab.Log != nil && rc.logReader != nil {
		lines, err := rc.logReader.ReadWindow(b.LogPos)
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("log 窗口读取失败：%v", err))
		} else {
			d, _ := logreader.CheckLog(lines, ab.Log.Require, ab.Log.Forbid, ab.Log.Sequence, ab.Log.Info)
			diffs = append(diffs, d...)
		}
	}
	for i := range ab.StoreCheck {
		sc := &ab.StoreCheck[i]
		query, err := replaceStr(rc.curRes, sc.Query)
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("store[%d] query 变量替换失败：%v", i, err))
			continue
		}
		s := rc.cfg.FindStore(sc.Store)
		if s == nil {
			diffs = append(diffs, fmt.Sprintf("store[%d] id %s 未注册", i, sc.Store))
			continue
		}
		resp, err := driver.Call(s, &driver.Request{
			Action: "query", Type: s.Type, Config: s.Config, Query: query,
		}, rc.cfg.DriverTimeoutMS, rc.rootDir)
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("store[%d] id=%s query 失败：%v", i, s.ID, err))
			continue
		}
		rows, ok := resp.Data.([]any)
		if !ok || len(rows) != 1 {
			diffs = append(diffs, fmt.Sprintf("store[%d] id=%s 应返回 1 行，实际 %d 行", i, s.ID, len(rows)))
			continue
		}
		exp, err := rc.curRes.ReplaceValue(sc.Expect) // 期望值同样做变量替换
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("store[%d] assert 变量替换失败：%v", i, err))
			continue
		}
		diffs = append(diffs, asserter.Check(rows[0], exp)...)
	}
	return diffs
}

// runStoreChecks 存储校验：逐条 query 走 driver，结果必须恰好一行
// （0 行 → 失败"未查到记录"；多行 → 失败"查询应加条件收敛到一行"），
// 对单行做部分匹配（写出才验，类型敏感）。driver 失败 → 退出码 2。
// 返回（退出码，每条的断言条目）。
func (rc *runCtx) runStoreChecks(res *variable.Resolver, checks []testcase.StoreCheck, title string) (int, []*report.AssertEntry) {
	var entries []*report.AssertEntry
	for i := range checks {
		sc := &checks[i]
		query, err := replaceStr(res, sc.Query)
		if err != nil {
			fmt.Printf("  ✗ %s：store[%d] query 变量替换失败：%v\n", title, i, err)
			entries = append(entries, &report.AssertEntry{Source: "store", Status: "fail", Hint: err.Error()})
			return int(executor.ToolErr), entries
		}
		s := rc.cfg.FindStore(sc.Store)
		if s == nil {
			fmt.Printf("  ✗ %s：id %s 未注册（加载期应已拦，属工具缺陷）\n", title, sc.Store)
			entries = append(entries, &report.AssertEntry{Source: "store", Status: "fail", Hint: "store 未注册"})
			return int(executor.ToolErr), entries
		}
		start := time.Now()
		resp, err := driver.Call(s, &driver.Request{
			Action: "query", Type: s.Type, Config: s.Config, Query: query,
		}, rc.cfg.DriverTimeoutMS, rc.rootDir)
		if err != nil {
			fmt.Printf("  ✗ %s（退出码 2）：id=%s query 失败：%v\n", title, s.ID, err)
			entries = append(entries, &report.AssertEntry{Source: "store", Status: "fail", Hint: err.Error()})
			return int(executor.ToolErr), entries
		}
		rows, ok := resp.Data.([]any)
		if !ok {
			fmt.Printf("  ✗ %s：driver query 返回非行数组（属工具/driver 缺陷）\n", title)
			entries = append(entries, &report.AssertEntry{Source: "store", Status: "fail", Hint: "driver 返回非行数组"})
			return int(executor.ToolErr), entries
		}
		dur := time.Since(start).Milliseconds()
		entry := &report.AssertEntry{Source: "store", Hint: fmt.Sprintf("id=%s", s.ID)}
		// 期望值也做变量替换（与断言期望值口径一致：request/assert/match/mock_response/store.assert）
		exp, err := res.ReplaceValue(sc.Expect)
		if err != nil {
			msg := fmt.Sprintf("store[%d] assert 变量替换失败：%v", i, err)
			fmt.Printf("  ✗ %s（退出码 2）：%s\n", title, msg)
			entry.Status = "fail"
			entry.Hint = msg
			entries = append(entries, entry)
			return int(executor.ToolErr), entries
		}
		if len(rows) == 0 {
			msg := fmt.Sprintf("id=%s 未查到记录（0 行）", s.ID)
			fmt.Printf("  ✗ %s（退出码 1）：store[%d] %s\n", title, i, msg)
			fmt.Printf("      query: %s\n", query)
			entry.Status = "fail"
			entry.Hint = msg + "；query: " + query
			entries = append(entries, entry)
			return int(executor.CaseFail), entries
		}
		if len(rows) > 1 {
			msg := fmt.Sprintf("id=%s 查到 %d 行——查询应加条件收敛到一行", s.ID, len(rows))
			fmt.Printf("  ✗ %s（退出码 1）：store[%d] %s\n", title, i, msg)
			fmt.Printf("      query: %s\n", query)
			entry.Status = "fail"
			entry.Hint = msg + "；query: " + query
			entries = append(entries, entry)
			return int(executor.CaseFail), entries
		}
		diffs := asserter.Check(rows[0], exp)
		if len(diffs) > 0 {
			fmt.Printf("  ✗ %s（退出码 1）：store[%d] id=%s 与期望不符（%dms）\n", title, i, s.ID, dur)
			fmt.Printf("      query: %s\n", query)
			for _, d := range diffs {
				fmt.Printf("      - %s\n", d)
			}
			entry.Status = "fail"
			entry.Hint = fmt.Sprintf("id=%s；query: %s", s.ID, query)
			entry.Diff = diffs
			entries = append(entries, entry)
			return int(executor.CaseFail), entries
		}
		fmt.Printf("      store[%d] id=%s（1 行，%dms）✓\n", i, s.ID, dur)
		entry.Status = "pass"
		entry.Expected = exp
		entry.Actual = rows[0]
		entries = append(entries, entry)
	}
	return int(executor.OK), entries
}

// stepDetail 步骤内容一行摘要（报告"跑了哪些步骤"）：请求行 / exec / 等待的期望项 / 校验对象。
// then 内嵌步骤追加在"随后"里（报告归属外层 async 步骤）。
func stepDetail(st *testcase.Step) string {
	switch {
	case st.Request != nil:
		d := st.Request.Method + " " + st.Request.Path
		if st.Assert != nil {
			d += "（含断言块）"
		}
		return d
	case st.Exec != nil:
		return fmt.Sprintf("exec %s：%s", st.Exec.Store, st.Exec.Run)
	case st.Async != nil:
		var parts []string
		for _, e := range st.Async.Expect {
			if e.Match == nil {
				continue
			}
			d := e.Match.Method + " " + e.Match.URL
			if e.Sticky {
				d += "（sticky）"
			}
			if e.Optional {
				d += "（optional）"
			}
			if e.AllowExtra {
				d += "（allow_extra）"
			}
			parts = append(parts, d)
		}
		d := "等待下游 " + strings.Join(parts, "、")
		if st.Async.TimeoutMS != nil {
			d += fmt.Sprintf("（timeout %dms）", *st.Async.TimeoutMS)
		}
		if len(st.Async.Then) > 0 {
			var inner []string
			for j := range st.Async.Then {
				inner = append(inner, stepDetail(&st.Async.Then[j]))
			}
			d += "；随后 " + strings.Join(inner, " → ")
		}
		return d
	case st.Assert != nil:
		var parts []string
		if st.Assert.Log != nil {
			lg := "日志"
			if len(st.Assert.Log.Require) > 0 {
				lg += " 含[" + strings.Join(st.Assert.Log.Require, ", ") + "]"
			}
			if len(st.Assert.Log.Forbid) > 0 {
				lg += " 禁[" + strings.Join(st.Assert.Log.Forbid, ", ") + "]"
			}
			parts = append(parts, lg)
		}
		for _, sc := range st.Assert.StoreCheck {
			parts = append(parts, fmt.Sprintf("store %s：%s", sc.Store, sc.Query))
		}
		return strings.Join(parts, "；")
	}
	return ""
}

// batchToDown 等待结束后把本批全部调用（命中+不符）转成报告明细——pass 也留档（还原现场）。
func batchToDown(batch *listener.Batch) []*report.DownCall {
	var out []*report.DownCall
	for _, call := range batch.Calls {
		out = append(out, &report.DownCall{
			ArrivePort: call.ArrivePort, Method: call.Method, URL: call.URL,
			Header: call.Header, Body: call.Body,
			Matched: call.Matched, Which: call.Which,
			RespStatus: call.RespStatus, RespBody: call.RespBody, RespDelay: call.RespDelayMS,
		})
	}
	for _, call := range batch.Mismatch {
		out = append(out, &report.DownCall{
			ArrivePort: call.ArrivePort, Method: call.Method, URL: call.URL,
			Header: call.Header, Body: call.Body,
			Matched: false, ParamErr: call.ParamErr,
			RespStatus: call.RespStatus, RespBody: call.RespBody,
		})
	}
	return out
}

func stepTitle(st *testcase.Step, idx, total int) string {
	if st.Name != "" {
		return st.Name
	}
	return fmt.Sprintf("步骤 %d/%d", idx+1, total)
}

func printSync(out *executor.SyncOutcome, title string) {
	if out.OK {
		fmt.Printf("  ✓ %s（%d %s，%dms）\n", title, out.RespStatus, statusWord(out.RespStatus), out.DurationMS)
		if len(out.Extracted) > 0 {
			var parts []string
			for k, v := range out.Extracted {
				parts = append(parts, fmt.Sprintf("%s=%v", k, v))
			}
			fmt.Printf("      提取变量：%s\n", strings.Join(parts, " "))
		}
		return
	}
	fmt.Printf("  ✗ %s（退出码 %d）：%s\n", title, int(out.Code), out.Desc)
	for _, d := range out.Diffs {
		fmt.Printf("      - %s\n", d)
	}
}

func statusWord(code int) string {
	if code >= 500 {
		return "5xx"
	}
	if code >= 400 {
		return "4xx"
	}
	return "OK"
}
