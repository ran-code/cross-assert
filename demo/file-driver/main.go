// file-driver 是自定义 store driver 的最小示例：用 JSON 行文件模拟文件存储。
//
// 协议与工具统一 driver 协议一致：stdin 读请求 JSON、stdout 写响应 JSON。
// 请求：{action, type, config, query, scripts, run}
// 响应：{ok, data, error}
//
// 存储形态：JSON 行文件，每行一个对象，对象必须含 "id" 字段。
// 语义（故意做得极简，自解释）：
//
//	query:  *                返回全部行（JSON 数组，0 行返回 []）
//	        <字段>=<值>       按字段过滤（字符串比较）
//	exec:   set <JSON对象>   按 id 插入或覆盖（upsert）
//	        del <字段>=<值>   删除匹配行
//	        clear            清空
//	reset:  scripts = reset.file 内容列表，每段必须是 JSON 数组（整批覆盖写入）
//	        run     = 内联命令，按 exec 语义执行（在 scripts 之后）
//
// config 用法：{"path": "<数据文件路径>"}（driver 按自己的协议使用 config，
// 工具不理解字段语义；相对路径按 driver 进程 cwd 解析）。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Request 与工具统一 driver 协议同构（demo 独立编译，本地定义同形结构）。
type Request struct {
	Action  string         `json:"action"`
	Type    string         `json:"type"`
	Config  map[string]any `json:"config,omitempty"`
	Query   string         `json:"query,omitempty"`
	Scripts []string       `json:"scripts,omitempty"`
	Run     string         `json:"run,omitempty"`
}

// Response 与工具统一 driver 协议同构。query → data 是行数组（0 行返回 []）；
// exec/reset → data 是 {"rows_affected": N}。
type Response struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

func fail(format string, args ...any) *Response {
	return &Response{OK: false, Error: fmt.Sprintf(format, args...)}
}

func rowsAffected(n int) *Response {
	return &Response{OK: true, Data: map[string]any{"rows_affected": n}}
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		write(fail("读 stdin 失败：%v", err))
		os.Exit(1)
	}
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		write(fail("请求 JSON 解析失败：%v", err))
		os.Exit(1)
	}
	var resp *Response
	switch req.Action {
	case "query":
		resp = doQuery(&req)
	case "exec":
		resp = doExec(&req)
	case "reset":
		resp = doReset(&req)
	default:
		resp = fail("未知 action：%s（支持 query/exec/reset）", req.Action)
	}
	write(resp)
	if !resp.OK {
		os.Exit(1)
	}
}

func write(resp *Response) {
	b, _ := json.Marshal(resp)
	fmt.Println(string(b))
}

// dataPath 取数据文件路径。
func dataPath(req *Request) (string, *Response) {
	p, _ := req.Config["path"].(string)
	if p == "" {
		return "", fail("config.path 未配置（文件存储的数据文件路径）")
	}
	return p, nil
}

// loadRows 读全部行；文件不存在视为空表（首次写入前合法状态）。
func loadRows(path string) ([]map[string]any, *Response) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []map[string]any{}, nil
	}
	if err != nil {
		return nil, fail("读数据文件失败：%v", err)
	}
	var rows []map[string]any
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fail("数据文件第 %d 行不是合法 JSON：%v", i+1, err)
		}
		rows = append(rows, row)
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return rows, nil
}

func saveRows(path string, rows []map[string]any) *Response {
	var b strings.Builder
	for _, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			return fail("行序列化失败：%v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fail("创建数据目录失败：%v", err)
		}
	}
	if err := os.WriteFile(path, []byte(b.String()), 0644); err != nil {
		return fail("写数据文件失败：%v", err)
	}
	return nil
}

func doQuery(req *Request) *Response {
	path, bad := dataPath(req)
	if bad != nil {
		return bad
	}
	rows, bad := loadRows(path)
	if bad != nil {
		return bad
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return fail("query 不能为空（* = 全部；<字段>=<值> = 过滤）")
	}
	var out []map[string]any
	if q == "*" {
		out = rows
	} else {
		field, value, ok := strings.Cut(q, "=")
		if !ok || field == "" {
			return fail("query 语法不合法：%s（* = 全部；<字段>=<值> = 过滤）", q)
		}
		for _, row := range rows {
			if fmt.Sprint(row[field]) == value {
				out = append(out, row)
			}
		}
	}
	if out == nil {
		out = []map[string]any{}
	}
	return &Response{OK: true, Data: out}
}

func doExec(req *Request) *Response {
	path, bad := dataPath(req)
	if bad != nil {
		return bad
	}
	rows, bad := loadRows(path)
	if bad != nil {
		return bad
	}
	rows, n, bad := applyRun(rows, req.Run)
	if bad != nil {
		return bad
	}
	if bad := saveRows(path, rows); bad != nil {
		return bad
	}
	return rowsAffected(n)
}

// applyRun 按 exec 语义执行一条命令，返回新行集与受影响行数。
func applyRun(rows []map[string]any, run string) ([]map[string]any, int, *Response) {
	op, arg, _ := strings.Cut(strings.TrimSpace(run), " ")
	arg = strings.TrimSpace(arg)
	switch op {
	case "set":
		var row map[string]any
		if err := json.Unmarshal([]byte(arg), &row); err != nil {
			return nil, 0, fail("set 参数不是合法 JSON 对象：%v", err)
		}
		id, _ := row["id"]
		if id == nil {
			return nil, 0, fail("set 的对象必须含 id 字段")
		}
		for i, old := range rows {
			if fmt.Sprint(old["id"]) == fmt.Sprint(id) {
				rows[i] = row
				return rows, 1, nil
			}
		}
		return append(rows, row), 1, nil
	case "del":
		field, value, ok := strings.Cut(arg, "=")
		if !ok || field == "" {
			return nil, 0, fail("del 参数语法：<字段>=<值>")
		}
		var kept []map[string]any
		n := 0
		for _, row := range rows {
			if fmt.Sprint(row[field]) == value {
				n++
				continue
			}
			kept = append(kept, row)
		}
		if kept == nil {
			kept = []map[string]any{}
		}
		return kept, n, nil
	case "clear":
		return []map[string]any{}, len(rows), nil
	default:
		return nil, 0, fail("未知命令：%s（支持 set/del/clear）", op)
	}
}

func doReset(req *Request) *Response {
	path, bad := dataPath(req)
	if bad != nil {
		return bad
	}
	// scripts：reset.file 内容列表，每段必须是 JSON 数组，整批覆盖写入（传内容不传路径）
	var rows []map[string]any
	for i, script := range req.Scripts {
		var batch []map[string]any
		if err := json.Unmarshal([]byte(script), &batch); err != nil {
			return fail("reset.file 第 %d 段不是合法 JSON 数组：%v", i+1, err)
		}
		rows = append(rows, batch...)
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	if bad := saveRows(path, rows); bad != nil {
		return bad
	}
	// run：内联命令，按 exec 语义执行（在 scripts 之后）
	if strings.TrimSpace(req.Run) != "" {
		rows, n, bad := applyRun(rows, req.Run)
		if bad != nil {
			return bad
		}
		if bad := saveRows(path, rows); bad != nil {
			return bad
		}
		return rowsAffected(n)
	}
	return rowsAffected(len(rows))
}
