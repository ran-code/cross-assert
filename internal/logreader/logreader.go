// Package logreader：一期任务 12——日志读取（offset 纯内存 + 轮转检测 + 增量读）。
//
// 读取策略（设计 v0.19 钉死）：
//   - offset 不配置、不持久化——纯内存，每次工具运行独立；path 指向单一活跃文件
//   - 基线 = 用例开始时该文件的当前末尾——只验本次运行产生的日志，不背历史日志
//   - 推进：步骤级 assert 读完增量后共享 offset 推进到读取结束位置；
//     内层 assert.assert 读"步骤开始→命中时刻"窗口、不推进（sticky 重读同段不失败）
//   - 轮转/截断：文件变小（copytruncate）或 inode 变化（rename 轮转）→ 从当前
//     活跃文件头部继续读；一期不扫归档——轮转瞬间未读的 require 行会漏，如实限制
package logreader

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

type Reader struct {
	path string

	pos      int64       // 共享 offset（已读到的字节位置）
	lastStat os.FileInfo // 上次读取时的文件身份（轮转检测，os.SameFile 跨平台）
}

func New(path string) *Reader {
	return &Reader{path: path}
}

// CaseBaseline 用例开始：基线 = 文件当前末尾。文件不存在 → 错误（log.path 配了但没日志可读，
// 属环境问题退出码 2——与 driver 失败同类）。
func (r *Reader) CaseBaseline() error {
	st, err := os.Stat(r.path)
	if err != nil {
		return fmt.Errorf("日志文件不可读：%s（%v）", r.path, err)
	}
	r.lastStat = st
	r.pos = st.Size()
	return nil
}

// SnapshotPos 当前共享 offset（内层窗口基点：步骤开始时刻）。
func (r *Reader) SnapshotPos() int64 { return r.pos }

// ReadNew 读增量并推进共享 offset（步骤级 assert 用）。返回新增的行。
func (r *Reader) ReadNew() ([]string, error) {
	lines, newPos, err := r.readFrom(r.pos)
	if err != nil {
		return nil, err
	}
	r.pos = newPos
	return lines, nil
}

// ReadWindow 读 [from, EOF) 的窗口，不推进共享 offset（内层 assert.assert 用：
// sticky 多次命中读同一段日志，不会因为第一次"消费"过就失败）。
func (r *Reader) ReadWindow(from int64) ([]string, error) {
	lines, _, err := r.readFrom(from)
	return lines, err
}

// readFrom 从 from 位置读到当前 EOF；读前做轮转检测。
// 返回（行列表，读取结束位置）。轮转发生时 from 失效，从新文件头读（如实限制）。
func (r *Reader) readFrom(from int64) ([]string, int64, error) {
	st, err := os.Stat(r.path)
	if err != nil {
		return nil, from, fmt.Errorf("日志文件不可读：%s（%v）", r.path, err)
	}
	pos := from
	if r.lastStat == nil || !os.SameFile(r.lastStat, st) || st.Size() < pos {
		// 轮转（rename 换了新文件）或截断（copytruncate 文件变小）→ 从活跃文件头继续读
		pos = 0
	}
	r.lastStat = st
	if st.Size() == pos {
		return nil, pos, nil
	}
	f, err := os.Open(r.path)
	if err != nil {
		return nil, pos, fmt.Errorf("日志文件打开失败：%s（%v）", r.path, err)
	}
	defer f.Close()
	if _, err := f.Seek(pos, 0); err != nil {
		return nil, pos, fmt.Errorf("日志文件 seek 失败：%v", err)
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	read := pos
	for sc.Scan() {
		lines = append(lines, sc.Text())
		read += int64(len(sc.Bytes())) + 1 // +1 换行；末行无换行时 read 会略超 EOF，下次按 size 判断
	}
	if sc.Err() != nil {
		return lines, read, fmt.Errorf("日志读取失败：%v", sc.Err())
	}
	if read > st.Size() {
		read = st.Size()
	}
	return lines, read, nil
}

// ---------- 日志断言判定（require / forbid / sequence / info） ----------

// CheckLog 对增量行集做断言判定。返回差异描述列表（空 = 通过）与 info 命中行。
// 匹配为行内子串（不引入正则——sequence 之外的复杂日志正则一期不做）。
func CheckLog(lines []string, require, forbid, sequence, info []string) (diffs []string, infoHits []string) {
	for _, p := range forbid {
		for _, l := range lines {
			if strings.Contains(l, p) {
				diffs = append(diffs, fmt.Sprintf("log.forbid：禁止出现的 %q 出现了（行：%s）", p, l))
				break
			}
		}
	}
	for _, p := range require {
		found := false
		for _, l := range lines {
			if strings.Contains(l, p) {
				found = true
				break
			}
		}
		if !found {
			diffs = append(diffs, fmt.Sprintf("log.require：%q 未出现在本次增量中", p))
		}
	}
	// sequence：按序出现（每个 pattern 在某行出现，行序递增）
	if len(sequence) > 0 {
		idx := 0
		for _, p := range sequence {
			found := false
			for ; idx < len(lines); idx++ {
				if strings.Contains(lines[idx], p) {
					found = true
					idx++
					break
				}
			}
			if !found {
				diffs = append(diffs, fmt.Sprintf("log.sequence：%q 未按序出现", p))
				break
			}
		}
	}
	for _, p := range info {
		for _, l := range lines {
			if strings.Contains(l, p) {
				infoHits = append(infoHits, l)
			}
		}
	}
	return diffs, infoHits
}

// RequireSatisfied require 的每行都出现（wait_ms 复查循环的退出条件）。
func RequireSatisfied(lines []string, require []string) bool {
	for _, p := range require {
		found := false
		for _, l := range lines {
			if strings.Contains(l, p) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
