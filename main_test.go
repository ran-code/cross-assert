// resolveService / hasTopLevelKey / hasServiceConfig 的行为测试。
// 自动发现是门禁正确性的关键路径：单服务识别、多服务拒绝、根配置目录不误判，都值得用例护住。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件失败：%v", err)
	}
}

func TestResolveServiceSingle(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "pay-service", "config.yaml"), "case:\n  - case/a.yaml\n")
	svc, err := resolveService(root)
	if err != nil {
		t.Fatalf("单服务应自动识别，报错：%v", err)
	}
	if svc != "pay-service" {
		t.Fatalf("识别结果错误：got %q want pay-service", svc)
	}
}

func TestResolveServiceMultiple(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "alpha-service", "config.yaml"), "case:\n  - case/a.yaml\n")
	writeFile(t, filepath.Join(root, "beta-service", "config.yaml"), "case:\n  - case/b.yaml\n")
	_, err := resolveService(root)
	if err == nil {
		t.Fatal("多服务省略服务名应报错，不能静默挑一个")
	}
	for _, name := range []string{"alpha-service", "beta-service"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("报错应列出候选 %s，实际：%v", name, err)
		}
	}
}

func TestResolveServiceNone(t *testing.T) {
	root := t.TempDir()
	// 根配置形态的目录（target/store，无 case 清单）不算服务目录——negtest 不应被误判
	writeFile(t, filepath.Join(root, "negtest", "config.yaml"), "target:\n  base_url: http://127.0.0.1:8080\n")
	_, err := resolveService(root)
	if err == nil {
		t.Fatal("零个服务应报错")
	}
	if !strings.Contains(err.Error(), "没有找到服务目录") {
		t.Fatalf("报错文案不符预期：%v", err)
	}
}

func TestHasTopLevelKey(t *testing.T) {
	yes := []byte("# 注释行\ncase:\n  - case/a.yaml\nlog:\n  path: x\n")
	if !hasTopLevelKey(yes, "case") {
		t.Fatal("顶层 case 键应命中")
	}
	if !hasTopLevelKey(yes, "log") {
		t.Fatal("顶层 log 键应命中")
	}
	// 缩进的 case（嵌套在别的键下）不算顶层键
	nested := []byte("target:\n  case: nested-value\n")
	if hasTopLevelKey(nested, "case") {
		t.Fatal("缩进的 case 不应命中")
	}
}

func TestHasServiceConfig(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "svc", "config.yml"), "case:\n")
	if !hasServiceConfig(root, "svc") {
		t.Fatal("config.yml 也算服务配置")
	}
	if hasServiceConfig(root, "missing") {
		t.Fatal("不存在的目录不应命中")
	}
}
