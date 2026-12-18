package logreader

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIncrementAndRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "svc.log")

	// 历史日志：基线之后不应再读到
	os.WriteFile(path, []byte("old line A\nold line B\n"), 0o644)
	r := New(path)
	if err := r.CaseBaseline(); err != nil {
		t.Fatalf("baseline: %v", err)
	}

	// 增量 1
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("new line 1\nnew line 2\n")
	f.Close()
	lines, err := r.ReadNew()
	if err != nil || len(lines) != 2 || lines[0] != "new line 1" {
		t.Fatalf("增量1 = %v, %v", lines, err)
	}
	// 再读：无新内容
	if lines, _ = r.ReadNew(); len(lines) != 0 {
		t.Fatalf("无新内容时应返回空，实际 %v", lines)
	}

	// copytruncate 截断：文件变小 → 从头继续读
	os.WriteFile(path, []byte("after truncate\n"), 0o644)
	lines, err = r.ReadNew()
	if err != nil || len(lines) != 1 || lines[0] != "after truncate" {
		t.Fatalf("截断后 = %v, %v", lines, err)
	}

	// rename 轮转：换新文件（inode 变化）→ 从新文件头读
	os.Rename(path, filepath.Join(dir, "svc.log.1"))
	os.WriteFile(path, []byte("fresh file\n"), 0o644)
	lines, err = r.ReadNew()
	if err != nil || len(lines) != 1 || lines[0] != "fresh file" {
		t.Fatalf("轮转后 = %v, %v", lines, err)
	}
}

func TestWindowDoesNotAdvance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "svc.log")
	os.WriteFile(path, []byte("history\n"), 0o644)
	r := New(path)
	r.CaseBaseline()
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("hit line\n")
	f.Close()

	pos := r.SnapshotPos() // 基线（=history 末尾）
	win, err := r.ReadWindow(pos)
	if err != nil || len(win) != 1 || win[0] != "hit line" {
		t.Fatalf("窗口 = %v, %v", win, err)
	}
	// 窗口读不推进：再读同一段（sticky 重读）结果一致
	win2, _ := r.ReadWindow(pos)
	if len(win2) != 1 {
		t.Fatalf("sticky 重读应同段，实际 %v", win2)
	}
	// 共享 offset 未动：步骤级读仍从基线拿全量增量
	all, _ := r.ReadNew()
	if len(all) != 1 || all[0] != "hit line" {
		t.Fatalf("步骤级增量 = %v", all)
	}
}
