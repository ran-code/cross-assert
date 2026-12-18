// Package config：一期任务 1——配置加载与校验。
//
// 配置规则：两层配置与覆盖、必填项与前置检查、根配置。
//
// 一条覆盖规则：除 case 外，所有配置一律按键/字段合并——对象按字段合并，数组按 id 合并（store）。
// case（用例入口清单 + 执行顺序）是服务自己声明的，不继承。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 合并后的完整配置。
type Config struct {
	RootDir         string   // 根目录：相对路径一律相对这里解析
	ServiceName     string   // 服务名 = 目录名
	DelayMS         int      // 步骤断言前观测等待，多层覆盖：步骤 > 服务 > 全局 > 默认 0
	DriverTimeoutMS int      // driver 调用超时，默认 5000
	ListenAddr      []string // 监听地址列表；不配时等价 ["18080"]
	TargetBaseURL   string   // 被测服务地址（必填）
	TargetTimeoutMS int      // 单个 sync 响应超时，默认 5000
	AsyncTimeoutMS  int      // async 等待默认超时，默认 5000
	Store           []Store
	LogPath         string   // 可选；用例用到日志断言才需要
	CaseFiles       []string // 服务配置声明的用例文件（相对根目录）
}

// Store 存储源注册表条目。
type Store struct {
	ID     string
	Type   string
	Driver string         // 可选：官方内置类型不写；./xxx = 命令行，http(s):// = HTTP
	Config map[string]any // 通用结构，工具不解释字段语义，原样透传给 driver
	Reset  *Reset
}

// Reset 每个 store 自己声明的清理方式；没配就不清理。
type Reset struct {
	Files []string // reset.file，相对根目录；先 file 后 run
	Run   string   // 内联语句，语法由 driver 定义
}

// 加载期错误集合：一次收集全部，拒绝开始时逐条报。
type LoadError struct {
	Errors []string
}

func (e *LoadError) Error() string {
	s := "配置加载失败（退出码 2）：\n"
	for _, msg := range e.Errors {
		s += "  - " + msg + "\n"
	}
	return s
}

func (e *LoadError) add(format string, args ...any) {
	e.Errors = append(e.Errors, fmt.Sprintf(format, args...))
}

// 环境变量占位符：${VAR}。
var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load 加载并合并根配置与服务配置，做加载期校验。全部通过才返回。
func Load(rootDir, serviceName string) (*Config, *LoadError) {
	le := &LoadError{}
	cfg := &Config{RootDir: rootDir, ServiceName: serviceName}

	// 默认值
	cfg.DelayMS = 0
	cfg.DriverTimeoutMS = 5000
	cfg.TargetTimeoutMS = 5000
	cfg.AsyncTimeoutMS = 5000

	rootRaw := map[string]any{}
	if err := readYAML(filepath.Join(rootDir, "config.yaml"), &rootRaw); err != nil {
		le.add("读取根配置 config.yaml：%v", err)
		return nil, le
	}
	svcRaw := map[string]any{}
	svcPath := filepath.Join(rootDir, serviceName, "config.yaml")
	if err := readYAML(svcPath, &svcRaw); err != nil {
		le.add("读取服务配置 %s：%v", svcPath, err)
		return nil, le
	}

	// ---- ${ENV} 替换：合并前对整份配置统一替换，无例外 ----
	// 必须在所有解析之前：标量字段（如 target.base_url）在解析时就被拷成字符串，
	// 替换晚了它们吃不到。store[].config 与 raw map 是同一引用，原地替换即生效。
	replaceEnvInMap(rootRaw, le)
	replaceEnvInMap(svcRaw, le)

	// ---- 标量字段合并：服务有则覆盖 ----
	applyInt := func(dst *int, key string) {
		if v, ok := svcRaw[key]; ok {
			if n, ok := toInt(v); ok {
				*dst = n
			} else {
				le.add("%s 必须是整数，实际 %v", key, v)
			}
		} else if v, ok := rootRaw[key]; ok {
			if n, ok := toInt(v); ok {
				*dst = n
			} else {
				le.add("%s 必须是整数，实际 %v", key, v)
			}
		}
	}
	applyInt(&cfg.DelayMS, "delay_ms")
	applyInt(&cfg.DriverTimeoutMS, "driver_timeout_ms")
	applyInt(&cfg.AsyncTimeoutMS, "async_timeout_ms")

	// ---- target：对象按字段合并 ----
	target := map[string]any{}
	mergeMap(target, asMap(rootRaw["target"]))
	mergeMap(target, asMap(svcRaw["target"]))
	cfg.TargetBaseURL, _ = target["base_url"].(string)
	if n, ok := toInt(target["timeout_ms"]); ok {
		cfg.TargetTimeoutMS = n
	}

	// ---- server.listen_addr：列表整体替换（无 id 可合并，服务写了就整个换）----
	for _, src := range []map[string]any{asMap(rootRaw["server"]), asMap(svcRaw["server"])} {
		if src == nil {
			continue
		}
		if la, ok := src["listen_addr"]; ok {
			if items, ok := la.([]any); ok {
				cfg.ListenAddr = nil
				for _, it := range items {
					cfg.ListenAddr = append(cfg.ListenAddr, fmt.Sprint(it))
				}
			}
		}
	}
	if len(cfg.ListenAddr) == 0 {
		cfg.ListenAddr = []string{"18080"}
	}

	// ---- log.path ----
	for _, src := range []map[string]any{asMap(rootRaw["log"]), asMap(svcRaw["log"])} {
		if src == nil {
			continue
		}
		if p, ok := src["path"].(string); ok && p != "" {
			cfg.LogPath = p
		}
	}

	// ---- store：数组按 id 合并 ----
	rootStores := storeList(rootRaw["store"], le, "根配置")
	svcStores := storeList(svcRaw["store"], le, "服务配置")
	byID := map[string]int{}
	for _, s := range rootStores {
		byID[s.ID] = len(cfg.Store)
		cfg.Store = append(cfg.Store, s)
	}
	for _, s := range svcStores {
		if i, ok := byID[s.ID]; ok {
			cfg.Store[i] = mergeStore(cfg.Store[i], s)
		} else {
			byID[s.ID] = len(cfg.Store)
			cfg.Store = append(cfg.Store, s)
		}
	}

	// ---- case：服务自声明，不继承 ----
	caseRaw, ok := svcRaw["case"]
	if !ok {
		le.add("服务配置缺少 case（用例入口清单）：%s", svcPath)
	} else {
		if items, ok := caseRaw.([]any); ok && len(items) > 0 {
			for _, it := range items {
				s := fmt.Sprint(it)
				// case 清单路径相对服务目录（服务自己声明入口）
				if _, err := os.Stat(filepath.Join(rootDir, serviceName, s)); err != nil {
					le.add("用例文件不存在：%s/%s", serviceName, s)
				}
				cfg.CaseFiles = append(cfg.CaseFiles, s)
			}
		} else {
			le.add("case 必须是非空数组")
		}
	}

	// ---- driver 命令行路径：加载期相对根目录解析为绝对路径 ----
	// 设计口径"相对路径一律相对根目录"在加载期一次落定；透传给 driver 的
	// config 内相对路径不在此解析（工具不理解字段语义），由 driver 子进程
	// 工作目录 = 根目录保证（见 driver.callCLI 的 cmd.Dir）。
	for i := range cfg.Store {
		d := cfg.Store[i].Driver
		isHTTP := strings.HasPrefix(d, "http://") || strings.HasPrefix(d, "https://")
		if d != "" && !isHTTP && !filepath.IsAbs(d) {
			cfg.Store[i].Driver = cfg.ResolvePath(d)
		}
	}

	// ---- target.base_url 必填（合并后）----
	if cfg.TargetBaseURL == "" {
		le.add("target.base_url 必填（根/服务配置都未设置）")
	}

	if len(le.Errors) > 0 {
		return nil, le
	}
	return cfg, nil
}

// ResolvePath 相对路径解析：一律相对根目录。
func (c *Config) ResolvePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.RootDir, p)
}

// FindStore 按 id 找注册表条目。
func (c *Config) FindStore(id string) *Store {
	for i := range c.Store {
		if c.Store[i].ID == id {
			return &c.Store[i]
		}
	}
	return nil
}

func readYAML(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, dst)
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func mergeMap(dst, src map[string]any) {
	for k, v := range src {
		dst[k] = v
	}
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

func storeList(v any, le *LoadError, where string) []Store {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []Store
	for _, it := range arr {
		m := asMap(it)
		if m == nil {
			le.add("%s store 条目必须是对象", where)
			continue
		}
		s := Store{}
		s.ID, _ = m["id"].(string)
		if s.ID == "" {
			le.add("%s store 条目缺 id", where)
			continue
		}
		s.Type, _ = m["type"].(string)
		if s.Type == "" {
			le.add("store %s 缺 type", s.ID)
		}
		s.Driver, _ = m["driver"].(string)
		if c, ok := m["config"].(map[string]any); ok {
			s.Config = c
		}
		if r, ok := m["reset"].(map[string]any); ok {
			rs := &Reset{}
			switch f := r["file"].(type) {
			case string:
				rs.Files = []string{f}
			case []any:
				for _, x := range f {
					rs.Files = append(rs.Files, fmt.Sprint(x))
				}
			}
			rs.Run, _ = r["run"].(string)
			if len(rs.Files) > 0 || rs.Run != "" {
				s.Reset = rs
			}
		}
		out = append(out, s)
	}
	return out
}

func mergeStore(base, over Store) Store {
	out := base
	if over.Type != "" {
		out.Type = over.Type
	}
	if over.Driver != "" {
		out.Driver = over.Driver
	}
	if over.Config != nil {
		m := map[string]any{}
		for k, v := range base.Config {
			m[k] = v
		}
		for k, v := range over.Config {
			m[k] = v
		}
		out.Config = m
	}
	if over.Reset != nil {
		out.Reset = over.Reset
	}
	return out
}

// replaceEnvInMap 深度遍历，替换 map/slice 中所有字符串值里的 ${VAR}。
// 环境变量不存在 → 记错拒绝开始；存在但为空 → 合法（替换为空串）。
func replaceEnvInMap(v any, le *LoadError) {
	replaceEnv(v, "", le)
}

func replaceEnv(v any, ctx string, le *LoadError) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok {
				t[k] = replaceEnvString(s, k, le)
			} else {
				replaceEnv(val, k, le)
			}
		}
	case []any:
		for i, val := range t {
			if s, ok := val.(string); ok {
				t[i] = replaceEnvString(s, ctx, le)
			} else {
				replaceEnv(val, ctx, le)
			}
		}
	}
}

func replaceEnvString(s, ctx string, le *LoadError) string {
	return envRe.ReplaceAllStringFunc(s, func(m string) string {
		name := envRe.FindStringSubmatch(m)[1]
		val, ok := os.LookupEnv(name)
		if !ok {
			le.add("环境变量不存在：%s（引用于 %s）", name, ctx)
			return m
		}
		return val // 空值合法，原样替换
	})
}
