// 核心服务回归测试工具——CLI 入口。
//
// `cross-assert run [服务名]` 跑完该服务所有用例（服务名省略时自动发现，见 resolveService），退出码三类：
//
//	0 = 全部通过；1 = 响应与期望不符（被测服务的错）；2 = 配置/环境/编排错误（工具或环境的错）。
package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ran-code/cross-assert/internal/config"
	"github.com/ran-code/cross-assert/internal/driver"
	"github.com/ran-code/cross-assert/internal/executor"
	"github.com/ran-code/cross-assert/internal/offdriver"
	"github.com/ran-code/cross-assert/internal/runner"
	"github.com/ran-code/cross-assert/internal/testcase"
	"github.com/ran-code/cross-assert/internal/version"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "driver" {
		// 官方 driver 入口：stdin JSON / stdout JSON，与自定义命令行 driver 同一协议
		offdriver.RunStdin()
		return
	}
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// 版本查询：version / -v / --version 等价，退出码 0（不是错误用法）
	if len(args) == 1 && (args[0] == "version" || args[0] == "-v" || args[0] == "--version") {
		fmt.Printf("cross-assert %s\n", version.Version)
		return int(executor.OK)
	}
	if len(args) < 1 || (args[0] != "run" && args[0] != "check") {
		fmt.Fprintln(os.Stderr, "用法：")
		fmt.Fprintln(os.Stderr, "  cross-assert check [服务名] [--root <项目目录>]      预校验：只校验配置与用例，不连库不执行")
		fmt.Fprintln(os.Stderr, "  cross-assert run [服务名] [用例id...] [--root <项目目录>]  回归执行（给用例 id 即子集重跑，前置依赖自动带入）")
		fmt.Fprintln(os.Stderr, "  服务名可省略：单服务项目自动识别；第一个位置参数不是服务目录名时，视为用例 id。多服务项目必须指名。")
		fmt.Fprintln(os.Stderr, "  cross-assert version（或 -v / --version）   查看版本")
		return int(executor.ToolErr)
	}
	service := ""
	root, err := os.Getwd()
	var pos []string // 位置参数（非 --root 选项）
	for i := 1; i < len(args); i++ {
		if args[i] == "--root" && i+1 < len(args) {
			root = args[i+1]
			i++
			continue
		}
		pos = append(pos, args[i])
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	_ = err

	// 位置参数解释：第一个若是根目录下的服务目录名 → 服务名；否则全部视为用例 id，
	// 服务名走自动发现。这样单服务项目里 `run pay-01-basic` 也能自然工作。
	if len(pos) > 0 && hasServiceConfig(root, pos[0]) {
		service = pos[0]
		pos = pos[1:]
	}

	// 服务名省略 → 自动发现（唯一服务才放行，绝不静默挑一个）
	if service == "" {
		s, serr := resolveService(root)
		if serr != nil {
			fmt.Fprintf(os.Stderr, "服务名省略，自动发现失败（退出码 2）：\n  - %v\n", serr)
			return int(executor.ToolErr)
		}
		service = s
	}

	var wanted []string // 子集重跑：指定要跑的用例 id（可多个；前置依赖自动闭包带入）
	if args[0] == "run" {
		wanted = pos
	}

	// 1-4. 全部静态校验（check 与 run 共用同一口径；check 到此为止，不连库不执行）
	cfg, cases, refs, unregistered, code := loadAndValidate(root, service)
	if code != 0 {
		return code
	}

	if args[0] == "check" {
		ids := make([]string, len(cases))
		for i, c := range cases {
			ids[i] = c.ID
		}
		fmt.Printf("校验通过：服务 %s｜用例 %d 条（%s）｜store 引用 %d 个\n", service, len(cases), strings.Join(ids, "、"), len(refs))
		if len(unregistered) > 0 {
			fmt.Printf("⚠ 提醒：case 目录下有未登记进 case 清单的用例文件（不会执行）：%s\n", strings.Join(unregistered, "、"))
		}
		return int(executor.OK)
	}

	// 连接预检（引用的 store ∪ 配了 reset 的 store）——check 不做，run 执行前做
	if err := precheckStores(cfg, refs, root); err != nil {
		fmt.Fprintf(os.Stderr, "连接预检失败（退出码 2）：\n  - %v\n", err)
		return int(executor.ToolErr)
	}

	// 5. 子集重跑：算依赖闭包（引用了 {{caseID.*}} 的前置用例自动带入），保序取子集
	var roles map[string][]string // 用例 id → 为哪些指定用例带入
	if len(wanted) > 0 {
		sub, r, err := selectSubset(cases, wanted)
		if err != nil {
			fmt.Fprintf(os.Stderr, "子集重跑失败（退出码 2）：\n  - %v\n", err)
			return int(executor.ToolErr)
		}
		cases = sub
		roles = r
		var depNames []string
		for id, forList := range roles {
			depNames = append(depNames, fmt.Sprintf("%s（被 %s 引用）", id, strings.Join(forList, "、")))
		}
		fmt.Printf("子集重跑：指定 %d 条：%s\n", len(wanted), strings.Join(wanted, "、"))
		if len(depNames) > 0 {
			fmt.Printf("⚠ 提醒：前置依赖自动带入 %d 条：%s——它们跑完的变量供指定用例引用，但不是本次要验证的对象\n", len(depNames), strings.Join(depNames, "、"))
		}
	}

	// 执行（root 传入供 reset 读脚本内容）
	fmt.Printf("服务 %s｜用例 %d 条｜target=%s\n", service, len(cases), cfg.TargetBaseURL)
	if len(unregistered) > 0 {
		fmt.Printf("⚠ 提醒：case 目录下有未登记进 case 清单的用例文件（本次未执行）：%s\n", strings.Join(unregistered, "、"))
	}
	return runner.RunCases(cfg, cases, root, service, unregistered, roles, refs)
}

// hasServiceConfig 判断目录名下是否直接放着服务配置（config.yaml / config.yml）——
// 用于区分"第一个位置参数是服务名还是用例 id"：是服务目录名就当服务名，否则当用例 id。
func hasServiceConfig(root, name string) bool {
	for _, n := range []string{"config.yaml", "config.yml"} {
		if _, err := os.Stat(filepath.Join(root, name, n)); err == nil {
			return true
		}
	}
	return false
}

// resolveService 服务名省略时的自动发现：扫描根目录下一层，找"服务目录"——
// 目录内含 config.yaml（或 config.yml）且顶层配置了 case 清单（根配置是 target/server/store，
// 没有 case 键，天然区分开）。只有一个候选 → 用它；零个或多个 → 报错说清，绝不静默挑一个：
// 多服务项目里"省略就跑第一个"会让门禁全绿却测错了对象，宁可让用户多打一个名字。
func resolveService(root string) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("根目录不可读：%s：%v", root, err)
	}
	var cands []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		for _, name := range []string{"config.yaml", "config.yml"} {
			data, rerr := os.ReadFile(filepath.Join(root, e.Name(), name))
			if rerr != nil {
				continue
			}
			if hasTopLevelKey(data, "case") {
				cands = append(cands, e.Name())
			}
			break
		}
	}
	switch len(cands) {
	case 1:
		return cands[0], nil
	case 0:
		return "", fmt.Errorf("根目录 %s 下没有找到服务目录（服务目录 = 内含 config.yaml 且配置了 case 清单的目录）", root)
	default:
		return "", fmt.Errorf("根目录下有多个服务（%s），省略服务名只支持单服务项目——请显式指明服务名", strings.Join(cands, "、"))
	}
}

// hasTopLevelKey 判断 YAML 文本顶层是否含指定键。不引 YAML 依赖，只认列首无缩进的 "key:" 行
// （配置按约定生成，注释行不会顶格写 "case:"）。
func hasTopLevelKey(data []byte, key string) bool {
	prefix := key + ":"
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// loadAndValidate 配置与用例的全部静态校验（check 子命令与 run 共用同一口径，避免两处校验分叉）：
// 配置加载合并 → 用例加载 → 变量静态校验 → log.path 条件必填 → store 引用校验。
// 不含连接预检（run 执行前单独做；check 不碰网络不碰库）。
// 返回：配置、用例、store 引用、未登记用例清单、退出码（0 = 全过）。
func loadAndValidate(root, service string) (*config.Config, []*testcase.Case, []string, []string, int) {
	// 1. 配置加载（含合并、${ENV}、必填校验）
	cfg, le := config.Load(root, service)
	if le != nil {
		fmt.Fprint(os.Stderr, le.Error())
		return nil, nil, nil, nil, int(executor.ToolErr)
	}

	// 2. 用例加载（id 唯一、结构校验、未知键、前置 sync、sticky 校验）
	cases, le2 := testcase.LoadCases(filepath.Join(root, service), cfg.CaseFiles)
	if le2 != nil {
		fmt.Fprint(os.Stderr, le2.Error())
		return nil, nil, nil, nil, int(executor.ToolErr)
	}

	// 3. 变量静态校验（引用未定义/跨用例引用未排前 → 拒绝开始）
	order := map[string]int{}
	allIDs := map[string]bool{}
	for i, c := range cases {
		order[c.ID] = i
		allIDs[c.ID] = true
	}
	for _, c := range cases {
		if err := testcase.ValidateVarRefs(c, order, allIDs); err != nil {
			fmt.Fprintf(os.Stderr, "用例加载失败（退出码 2）：\n  - %v\n", err)
			return nil, nil, nil, nil, int(executor.ToolErr)
		}
	}

	// 4. store 引用校验 + log.path 条件必填
	if err := requireLogPathIfNeeded(cfg, cases); err != nil {
		fmt.Fprintf(os.Stderr, "用例加载失败（退出码 2）：\n  - %v\n", err)
		return nil, nil, nil, nil, int(executor.ToolErr)
	}
	refs, err := validateStoreRefs(cfg, cases)
	if err != nil {
		fmt.Fprintf(os.Stderr, "用例加载失败（退出码 2）：\n  - %v\n", err)
		return nil, nil, nil, nil, int(executor.ToolErr)
	}
	unregistered := findUnregisteredCases(filepath.Join(root, service), cfg.CaseFiles)
	return cfg, cases, refs, unregistered, int(executor.OK)
}

// selectSubset 从全量用例中选出指定用例 + 依赖闭包（保持清单原顺序）。
// roles：闭包带入的用例 → 为哪些指定用例带入（只记直接引用者，够定位）。
func selectSubset(cases []*testcase.Case, wanted []string) ([]*testcase.Case, map[string][]string, error) {
	byID := map[string]*testcase.Case{}
	for _, c := range cases {
		byID[c.ID] = c
	}
	for _, id := range wanted {
		if byID[id] == nil {
			return nil, nil, fmt.Errorf("用例 %s 不在服务清单里（清单内可用：%s）", id, func() string {
				ids := make([]string, len(cases))
				for i, c := range cases {
					ids[i] = c.ID
				}
				return strings.Join(ids, "、")
			}())
		}
	}
	// 闭包：从指定用例出发，沿直接引用扩散到所有前置
	take := map[string]bool{}
	var addRefs func(c *testcase.Case, forID string)
	roles := map[string][]string{}
	addRefs = func(c *testcase.Case, forID string) {
		for _, ref := range testcase.CaseRefsOf(c) {
			if take[ref] {
				continue
			}
			take[ref] = true
			roles[ref] = append(roles[ref], forID)
			if byID[ref] != nil {
				addRefs(byID[ref], forID)
			}
		}
	}
	for _, id := range wanted {
		take[id] = true
		addRefs(byID[id], id)
	}
	var sub []*testcase.Case
	for _, c := range cases { // 保序：清单原顺序就是执行顺序
		if take[c.ID] {
			sub = append(sub, c)
		}
	}
	return sub, roles, nil
}

// findUnregisteredCases 扫描服务 case 目录，找出存在但未登记进 case 清单的用例文件。
// 只提醒不报错——放草稿/暂缓用例是合法场景；提醒为的是"新增用例忘了登记"的静默漏跑。
func findUnregisteredCases(serviceDir string, caseFiles []string) []string {
	caseDir := filepath.Join(serviceDir, "case")
	entries, err := os.ReadDir(caseDir)
	if err != nil {
		return nil // 没有 case 目录（清单可能引用别处文件）不算问题
	}
	registered := map[string]bool{}
	for _, f := range caseFiles {
		registered[filepath.Clean(f)] = true
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		rel := filepath.Clean(filepath.Join("case", e.Name()))
		if !registered[rel] {
			out = append(out, rel)
		}
	}
	return out
}

// validateStoreRefs 收集全部用例引用的 store id，检查注册表里存在。
// 返回引用集合（连接预检范围用：引用的 store ∪ 配了 reset 的 store）。
func validateStoreRefs(cfg *config.Config, cases []*testcase.Case) ([]string, error) {
	var refs []string
	var walkAssert func(ab *testcase.AssertBlock)
	walkAssert = func(ab *testcase.AssertBlock) {
		if ab == nil {
			return
		}
		for _, sc := range ab.StoreCheck {
			refs = append(refs, sc.Store)
		}
	}
	var walk func(steps []testcase.Step)
	walk = func(steps []testcase.Step) {
		for i := range steps {
			st := &steps[i]
			if st.Exec != nil {
				refs = append(refs, st.Exec.Store)
			}
			walkAssert(st.Assert)
			if st.Async != nil {
				for j := range st.Async.Expect {
					walkAssert(st.Async.Expect[j].Assert)
				}
				walk(st.Async.Then)
			}
		}
	}
	for _, c := range cases {
		walk(c.Steps)
	}
	for _, id := range refs {
		if cfg.FindStore(id) == nil {
			return nil, fmt.Errorf("store id 未注册：%s（引用于用例，根/服务配置 store 注册表里没有）", id)
		}
	}
	// reset 范围：配了 reset 的 store 即使没被用例引用也在预检范围内（全量前必然调用）
	seen := map[string]bool{}
	for _, id := range refs {
		seen[id] = true
	}
	for i := range cfg.Store {
		if cfg.Store[i].Reset != nil && !seen[cfg.Store[i].ID] {
			refs = append(refs, cfg.Store[i].ID)
			seen[cfg.Store[i].ID] = true
		}
	}
	return refs, nil
}

// requireLogPathIfNeeded 条件必填：用例含日志断言（require/forbid/sequence）或
// log.wait_ms 才要求 log.path——日志源不验证就不用配，log.path 是可选参数。
func requireLogPathIfNeeded(cfg *config.Config, cases []*testcase.Case) error {
	var walkAssert func(ab *testcase.AssertBlock) bool
	walkAssert = func(ab *testcase.AssertBlock) bool {
		if ab == nil {
			return false
		}
		if ab.Log != nil {
			return true
		}
		for i := range ab.StoreCheck {
			_ = i
		}
		return false
	}
	var walk func(steps []testcase.Step) bool
	walk = func(steps []testcase.Step) bool {
		for i := range steps {
			st := &steps[i]
			if walkAssert(st.Assert) {
				return true
			}
			if st.Async != nil {
				for j := range st.Async.Expect {
					if walkAssert(st.Async.Expect[j].Assert) {
						return true
					}
				}
				if walk(st.Async.Then) {
					return true
				}
			}
		}
		return false
	}
	need := false
	for _, c := range cases {
		if walk(c.Steps) {
			need = true
			break
		}
	}
	if need && cfg.LogPath == "" {
		return fmt.Errorf("用例含日志断言，但未配置 log.path（日志源验证时必填）")
	}
	return nil
}

// precheckStores 连接预检：只查本次要用的（引用的 store ∪ 配了 reset 的 store），
// 检查到 driver 层为止——命令行 driver 查路径存在可执行、HTTP driver 查端口可达
// （不发协议请求）、官方 driver 工具自带随工具自检。存储本体不预检（首次调用报，退出码 2）。
func precheckStores(cfg *config.Config, refs []string, root string) error {
	for _, id := range refs {
		s := cfg.FindStore(id)
		if s == nil {
			continue
		}
		if s.Driver == "" {
			continue // 官方 driver：工具自带，无需预检
		}
		if driver.IsHTTP(s.Driver) {
			u, err := url.Parse(s.Driver)
			if err != nil {
				return fmt.Errorf("store %s：driver 地址解析失败：%v", id, err)
			}
			host := u.Hostname()
			if u.Port() == "" {
				if u.Scheme == "https" {
					host += ":443"
				} else {
					host += ":80"
				}
			} else {
				host += ":" + u.Port()
			}
			conn, err := net.DialTimeout("tcp", host, 3*time.Second)
			if err != nil {
				return fmt.Errorf("store %s：HTTP driver 端口不可达（%s）：%v", id, host, err)
			}
			_ = conn.Close()
			continue
		}
		// 命令行 driver：路径相对根目录，存在且是可执行文件
		p := s.Driver
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("store %s：命令行 driver 路径不存在：%s", id, p)
		}
		if st.IsDir() || st.Mode()&0o111 == 0 {
			return fmt.Errorf("store %s：命令行 driver 不是可执行文件：%s", id, p)
		}
	}
	return nil
}
