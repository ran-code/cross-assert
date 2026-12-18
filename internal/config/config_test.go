package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMergeStore(t *testing.T) {
	base := Store{
		ID: "db", Type: "mysql", Driver: "",
		Config: map[string]any{"host": "127.0.0.1", "port": 3306, "user": "root"},
	}
	over := Store{
		ID: "db", Type: "", Driver: "./my-driver",
		Config: map[string]any{"port": 3307, "password": "secret"},
	}
	got := mergeStore(base, over)
	want := Store{
		ID: "db", Type: "mysql", Driver: "./my-driver",
		Config: map[string]any{"host": "127.0.0.1", "port": 3307, "user": "root", "password": "secret"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mergeStore = %+v，期望 %+v", got, want)
	}
	// 合并不该改原对象
	if base.Config["port"] != 3306 {
		t.Errorf("base.Config 被改动：port=%v", base.Config["port"])
	}
}

func TestReplaceEnvInMap(t *testing.T) {
	t.Setenv("CA_TEST_HOST", "db.internal")
	t.Setenv("CA_TEST_EMPTY", "")
	raw := map[string]any{
		"scalar": "${CA_TEST_HOST}",
		"empty":  "${CA_TEST_EMPTY}",
		"nested": map[string]any{"password": "${CA_TEST_HOST}"},
		"list":   []any{"${CA_TEST_HOST}", 42},
	}
	le := &LoadError{}
	replaceEnvInMap(raw, le)
	if len(le.Errors) != 0 {
		t.Fatalf("不应有错误：%v", le.Errors)
	}
	if raw["scalar"] != "db.internal" || raw["empty"] != "" {
		t.Errorf("scalar/empty 替换失败：%v", raw)
	}
	if raw["nested"].(map[string]any)["password"] != "db.internal" {
		t.Errorf("嵌套 map 替换失败：%v", raw["nested"])
	}
	if raw["list"].([]any)[0] != "db.internal" {
		t.Errorf("列表替换失败：%v", raw["list"])
	}
}

func TestReplaceEnvMissingReportedOnce(t *testing.T) {
	raw := map[string]any{"password": "${CA_TEST_MISSING_XYZ}"}
	le := &LoadError{}
	replaceEnvInMap(raw, le)
	if len(le.Errors) != 1 {
		t.Fatalf("单次替换对缺失变量应只报一条，实际 %d 条：%v", len(le.Errors), le.Errors)
	}
	// 注意：缺失时占位符原样保留，再调一次还会再报一条——所以 Load 只能调一次。
	// Load 只报一次的验收见 TestLoadEnvMissingLoadError。
}

func TestLoadEnvInScalar(t *testing.T) {
	dir := t.TempDir()
	svc := filepath.Join(dir, "svc")
	if err := os.MkdirAll(svc, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "config.yaml"), "target:\n  base_url: ${CA_TEST_BASE_URL}\n")
	write(filepath.Join(svc, "config.yaml"), "case:\n  - case/a.yaml\n")
	if err := os.MkdirAll(filepath.Join(svc, "case"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(svc, "case", "a.yaml"), "id: a\nstep: []\n")
	t.Setenv("CA_TEST_BASE_URL", "http://example.com:8080")

	cfg, le := Load(dir, "svc")
	if le != nil {
		t.Fatalf("Load 失败：%v", le)
	}
	if cfg.TargetBaseURL != "http://example.com:8080" {
		t.Errorf("标量字段没吃到环境变量替换：%q", cfg.TargetBaseURL)
	}
}

func TestLoadEnvMissingLoadError(t *testing.T) {
	dir := t.TempDir()
	svc := filepath.Join(dir, "svc")
	_ = os.MkdirAll(filepath.Join(svc, "case"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("target:\n  base_url: ${CA_TEST_NOPE_123}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(svc, "config.yaml"), []byte("case:\n  - case/a.yaml\n"), 0o644)
	_ = os.WriteFile(filepath.Join(svc, "case", "a.yaml"), []byte("id: a\nstep: []\n"), 0o644)

	_, le := Load(dir, "svc")
	if le == nil {
		t.Fatal("环境变量缺失应失败")
	}
	count := strings.Count(le.Error(), "CA_TEST_NOPE_123")
	if count != 1 {
		t.Errorf("缺失变量应只出现一次，实际 %d 次：%s", count, le.Error())
	}
}
