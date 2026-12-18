// Package offdriver：官方 driver 内置实现（工具自带，随工具分发）。
//
// `cross-assert driver` 子命令：stdin 收请求 JSON、stdout 写响应 JSON——与自定义命令行
// driver 完全同一套协议。内置 mysql / redis，按请求 type 路由；后续类型照同
// 模式加。拼串与特殊字符编码归本 driver：MySQL 按 DSN 规则拼串，redis 拼地址
// ——工具只透传通用字段原文。
//
// query：返回 data = 行对象数组（保留原始类型：整数/小数/字符串/null；
// 时间转 ISO 8601 字符串）。
// exec：返回 data = {rows_affected: N}。
// reset：scripts（文件内容列表，SQL 多语句可整段执行）先、run 后按序执行；
// 返回 data = {rows_affected: N}（各条累加）。
// redis 语义：query/exec/run 的语句是 redis 命令行（如 `GET key`、
// `SET key val`）；`DEL <含通配符的 pattern>` 自动展开为 SCAN+DEL
// （rows_affected = 删除个数）；query 结果统一包成 [{result: <值>}] 行对象数组。
package offdriver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"

	"github.com/ran-code/cross-assert/internal/driver"
)

// Handle 处理一条 driver 请求（官方内置类型入口）。
func Handle(req *driver.Request) *driver.Response {
	switch req.Type {
	case "mysql":
		return handleMySQL(req)
	case "redis":
		return handleRedis(req)
	default:
		return fail("官方 driver 未内置类型 %s（内置：mysql、redis；其他存储用自定义 driver）", req.Type)
	}
}

// RunStdin 命令行入口：stdin 读请求、stdout 写响应。
func RunStdin() {
	var req driver.Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		writeResp(fail("请求 JSON 解析失败：%v", err))
		os.Exit(1)
	}
	writeResp(Handle(&req))
}

func writeResp(resp *driver.Response) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(resp)
}

func fail(format string, args ...any) *driver.Response {
	return &driver.Response{OK: false, Error: fmt.Sprintf(format, args...)}
}

// ---------- mysql ----------

func handleMySQL(req *driver.Request) *driver.Response {
	c := req.Config
	host := str(c, "host", "localhost")
	port := intVal(c["port"], 3306)
	user := str(c, "user", "root")
	password := str(c, "password", "")
	database := str(c, "database", "")
	// 拼串归 driver：按 MySQL DSN 规则拼；multiStatements 支持整段脚本执行。
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&multiStatements=true&timeout=5s",
		user, password, host, port, database)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fail("mysql 打开连接失败：%v", err)
	}
	defer db.Close()
	db.SetConnMaxLifetime(30 * time.Second)

	switch req.Action {
	case "query":
		rows, err := queryRows(db, req.Query)
		if err != nil {
			return fail("mysql query 失败：%v", err)
		}
		return &driver.Response{OK: true, Data: rows}
	case "exec":
		n, err := execOne(db, req.Run)
		if err != nil {
			return fail("mysql exec 失败：%v", err)
		}
		return &driver.Response{OK: true, Data: map[string]any{"rows_affected": n}}
	case "reset":
		total := int64(0)
		for _, s := range req.Scripts {
			n, err := execOne(db, s)
			if err != nil {
				return fail("mysql reset 脚本执行失败：%v", err)
			}
			total += n
		}
		if req.Run != "" {
			n, err := execOne(db, req.Run)
			if err != nil {
				return fail("mysql reset run 执行失败：%v", err)
			}
			total += n
		}
		return &driver.Response{OK: true, Data: map[string]any{"rows_affected": total}}
	default:
		return fail("未知 action：%s", req.Action)
	}
}

// queryRows 查询并保留原始类型（按列 ScanType 扫描；时间转 ISO 8601 字符串）。
func queryRows(db *sql.DB, query string) ([]map[string]any, error) {
	rs, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	types, err := rs.ColumnTypes()
	if err != nil {
		return nil, err
	}
	var out []map[string]any = make([]map[string]any, 0) // 空结果也返回 []（不是 null）——一行语义需要区分 0 行
	for rs.Next() {
		vals := make([]any, len(cols))
		for i, t := range types {
			vals[i] = reflectNew(t.ScanType())
		}
		if err := rs.Scan(vals...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, name := range cols {
			row[name] = normalize(vals[i])
		}
		out = append(out, row)
	}
	return out, rs.Err()
}

func execOne(db *sql.DB, stmt string) (int64, error) {
	res, err := db.Exec(stmt)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, nil
}

func str(m map[string]any, k, def string) string {
	if v, ok := m[k].(string); ok && v != "" {
		return v
	}
	return def
}

func intVal(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		var n int
		_, _ = fmt.Sscanf(t, "%d", &n)
		if n != 0 {
			return n
		}
	}
	return def
}

// ---------- redis ----------

func handleRedis(req *driver.Request) *driver.Response {
	c := req.Config
	host := str(c, "host", "localhost")
	port := intVal(c["port"], 6379)
	addr := fmt.Sprintf("%s:%d", host, port)
	rdb := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: str(c, "password", ""),
		DB:       intVal(c["database"], 0),
	})
	defer rdb.Close()
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		return fail("redis 连接失败（%s db=%d）：%v", addr, intVal(c["database"], 0), err)
	}

	switch req.Action {
	case "query":
		v, err := runRedisCmd(rdb, ctx, req.Query)
		if err != nil {
			return fail("redis query 失败：%v", err)
		}
		return &driver.Response{OK: true, Data: wrapRows(v)}
	case "exec":
		v, err := runRedisCmd(rdb, ctx, req.Run)
		if err != nil {
			return fail("redis exec 失败：%v", err)
		}
		return &driver.Response{OK: true, Data: map[string]any{"rows_affected": affectedOf(v)}}
	case "reset":
		total := int64(0)
		for _, s := range req.Scripts {
			n, err := resetRedis(rdb, ctx, s)
			if err != nil {
				return fail("redis reset 脚本执行失败：%v", err)
			}
			total += n
		}
		if req.Run != "" {
			n, err := resetRedis(rdb, ctx, req.Run)
			if err != nil {
				return fail("redis reset run 执行失败：%v", err)
			}
			total += n
		}
		return &driver.Response{OK: true, Data: map[string]any{"rows_affected": total}}
	default:
		return fail("未知 action：%s", req.Action)
	}
}

// runRedisCmd 执行一条 redis 命令（空白切分；不支持带空格的值——一期够用，如实限制）。
func runRedisCmd(rdb *redis.Client, ctx context.Context, line string) (any, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return nil, fmt.Errorf("命令为空")
	}
	args := make([]any, len(fields))
	for i, f := range fields {
		args[i] = f
	}
	v, err := rdb.Do(ctx, args...).Result()
	// key 不存在等"值为空"是正常查询结果（null），不是错误——store 可用 null 验
	if err == redis.Nil {
		return nil, nil
	}
	return v, err
}

// resetRedis 执行一条 reset 命令；DEL <pattern> 含通配符时展开为 SCAN+DEL。
func resetRedis(rdb *redis.Client, ctx context.Context, line string) (int64, error) {
	args := strings.Fields(line)
	if len(args) == 0 {
		return 0, fmt.Errorf("命令为空")
	}
	if strings.EqualFold(args[0], "DEL") && len(args) == 2 && strings.ContainsAny(args[1], "*?[") {
		return scanDelete(rdb, ctx, args[1])
	}
	if _, err := runRedisCmd(rdb, ctx, line); err != nil {
		return 0, err
	}
	return 1, nil
}

func scanDelete(rdb *redis.Client, ctx context.Context, pattern string) (int64, error) {
	var total int64
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return total, err
		}
		if len(keys) > 0 {
			n, err := rdb.Del(ctx, keys...).Result()
			if err != nil {
				return total, err
			}
			total += n
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return total, nil
}

// wrapRows 把 redis 单命令结果统一包成行对象数组（[{result: v}]），
// 与 mysql 的行集形态对齐——store 恰好一行语义共用。
func wrapRows(v any) []map[string]any {
	if list, ok := v.([]any); ok {
		out := make([]map[string]any, len(list))
		for i, e := range list {
			out[i] = map[string]any{"result": e}
		}
		return out
	}
	return []map[string]any{{"result": v}}
}

func affectedOf(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case string:
		return 1
	}
	return 1
}

// reflectNew 按列 ScanType 造一个可 Scan 的指针。
func reflectNew(t reflect.Type) any {
	if t == nil {
		var v any
		return &v
	}
	return reflect.New(t).Interface()
}

// normalize 把 Scan 出来的指针值转成 JSON 友好的值：解指针、[]byte 转字符串、
// time.Time 转 ISO 8601 字符串、null 保持 null。
func normalize(v any) any {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		v = rv.Elem().Interface()
	}
	switch t := v.(type) {
	case []byte:
		return string(t)
	case time.Time:
		return t.Format("2006-01-02T15:04:05.000Z07:00")
	}
	return v
}
